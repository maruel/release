package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/maruel/roundtrippers"
)

// maxRedirects matches the net/http default that a custom CheckRedirect replaces.
const maxRedirects = 10

// githubClient calls the REST and GraphQL APIs of one GitHub host with one token per run.
//
// Immutable.
type githubClient struct {
	api     *url.URL // REST root with a trailing slash.
	graphql string
	uploads string // Host serving release asset uploads.
	token   string
}

// newGitHubClient reads the token for id's host from, in order, GH_TOKEN and
// GITHUB_TOKEN (GH_ENTERPRISE_TOKEN and GITHUB_ENTERPRISE_TOKEN for GitHub
// Enterprise Server, as gh does), `gh auth token` and `git credential fill`.
// A gh login with --expiring makes `gh auth token` refresh and print a
// short-lived token.
func newGitHubClient(ctx context.Context, id *repositoryID) (*githubClient, error) {
	host := id.host
	vars := []string{"GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}
	c := &githubClient{api: &url.URL{Scheme: "https", Host: host, Path: "/api/v3/"}, graphql: "https://" + host + "/api/graphql", uploads: host}
	if host == "github.com" || strings.HasSuffix(host, ".ghe.com") {
		vars = []string{"GH_TOKEN", "GITHUB_TOKEN"}
		c.api = &url.URL{Scheme: "https", Host: "api." + host, Path: "/"}
		c.graphql = c.api.String() + "graphql"
		c.uploads = "uploads." + host
	}
	if c.token = githubToken(ctx, host, vars); c.token == "" {
		if _, err := exec.LookPath("gh"); err == nil {
			return nil, fmt.Errorf("no GitHub token for %s: run `gh auth login --hostname %s --expiring`, set %s, or store an HTTPS Git credential", host, host, vars[0])
		}
		return nil, fmt.Errorf("no GitHub token for %s: set %s to a token created at %s or printed by `gh auth token --hostname %s` on a computer logged in with gh, or store an HTTPS Git credential", host, vars[0], id.tokenURL(), host)
	}
	return c, nil
}

// getJSON decodes the response for a path relative to the REST root.
func (c *githubClient) getJSON(ctx context.Context, path string, out any) error {
	resp, err := c.get(ctx, path, "")
	if err != nil {
		return err
	}
	return decode(resp, out)
}

// getRaw returns a file's bytes from the contents API.
func (c *githubClient) getRaw(ctx context.Context, path string) ([]byte, error) {
	resp, err := c.get(ctx, path, "application/vnd.github.raw+json")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	// Bound memory for a mistakenly oversized file.
	data, err := readBounded(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", resp.Request.URL.Redacted(), err)
	}
	return data, nil
}

// errPageLimit reports a listing with more pages than its caller reads.
var errPageLimit = errors.New("listing exceeds the page limit")

// getPages decodes every page of a listing of T.
func (c *githubClient) getPages[T any](ctx context.Context, path string) ([]T, error) {
	var all []T
	for page, err := range c.pages[[]T](ctx, path, math.MaxInt) {
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
	}
	return all, nil
}

// pages decodes each page of a listing into P, following Link rel="next",
// and requests no further page once the consumer stops. After maxPages pages,
// it yields [errPageLimit] when GitHub links another page.
func (c *githubClient) pages[P any](ctx context.Context, path string, maxPages int) iter.Seq2[P, error] {
	return func(yield func(P, error) bool) {
		for n, next := 0, path; next != ""; n++ {
			var page P
			if n == maxPages {
				yield(page, errPageLimit)
				return
			}
			resp, err := c.get(ctx, next, "")
			if err != nil {
				yield(page, err)
				return
			}
			next = nextPage(resp.Header.Get("Link"))
			if err := decode(resp, &page); err != nil {
				yield(page, err)
				return
			}
			if !yield(page, nil) {
				return
			}
		}
	}
}

// sendJSON encodes in as the request body and decodes the response into out
// unless out is nil. A non-empty apiVersion selects X-GitHub-Api-Version.
func (c *githubClient) sendJSON(ctx context.Context, method, path, apiVersion string, in, out any) error {
	req, err := c.newJSONRequest(ctx, method, path, in)
	if err != nil {
		return err
	}
	if apiVersion != "" {
		req.Header.Set("X-Github-Api-Version", apiVersion)
	}
	resp, err := c.send(req, false)
	if err != nil {
		return err
	}
	if out == nil {
		return resp.Body.Close()
	}
	return decode(resp, out)
}

// query runs a GraphQL query and decodes its data into out.
func (c *githubClient) query(ctx context.Context, query string, vars map[string]string, out any) error {
	req, err := c.newJSONRequest(ctx, http.MethodPost, c.graphql, graphqlRequest{Query: query, Variables: vars})
	if err != nil {
		return err
	}
	httpResp, err := c.send(req, true)
	if err != nil {
		return err
	}
	var resp graphqlResponse
	if err := decode(httpResp, &resp); err != nil {
		return err
	}
	if len(resp.Errors) != 0 {
		msgs := make([]string, len(resp.Errors))
		for i, e := range resp.Errors {
			msgs[i] = e.Message
		}
		return fmt.Errorf("GraphQL: %s", strings.Join(msgs, "; "))
	}
	return json.Unmarshal(resp.Data, out)
}

// upload sends the first size bytes of r as release asset name. uploadURL is
// the release's upload_url template.
//
// A retry rereads r through GetBody instead of buffering the asset. GitHub
// rejects a second asset with the same name, so a retry after a lost response
// fails and the caller finds the asset by rereading the draft.
func (c *githubClient) upload(ctx context.Context, uploadURL, name string, r io.ReaderAt, size int64) error {
	base, _, _ := strings.Cut(uploadURL, "{")
	req, err := c.newRequest(ctx, http.MethodPost, base+"?name="+url.QueryEscape(name), io.NewSectionReader(r, 0, size))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.ContentLength = size
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(io.NewSectionReader(r, 0, size)), nil }
	resp, err := c.send(req, true)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func (c *githubClient) get(ctx context.Context, path, accept string) (*http.Response, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	return c.send(req, true)
}

// newRequest resolves path against the REST root.
func (c *githubClient) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	u, err := c.api.Parse(path)
	if err != nil {
		return nil, err
	}
	if err := c.checkOrigin(u); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body) // #nosec G704 -- checkOrigin limits requests to this client's GitHub hosts.
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	return req, nil
}

// newJSONRequest encodes in as the request body.
func (c *githubClient) newJSONRequest(ctx context.Context, method, path string, in any) (*http.Request, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	req, err := c.newRequest(ctx, method, path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

// checkOrigin allows only the HTTPS API, GraphQL and upload origins of this
// client to receive the token. Ports and subdomains are distinct origins.
func (c *githubClient) checkOrigin(u *url.URL) error {
	if u.Scheme != "https" || (u.Host != c.api.Host && u.Host != c.uploads) {
		return fmt.Errorf("refusing to send the GitHub token to %s", u.Redacted())
	}
	return nil
}

// send returns the response of a 2xx status; the caller closes its body.
//
// net/http keeps Authorization on a redirect to the same hostname over plain
// HTTP, another port or a subdomain, so each redirect passes checkOrigin. A
// renamed repository still redirects within the API origin.
//
// With retry, a transient failure is retried under retryPolicy. Only reads and
// uploads retry: replaying a release creation or a workflow dispatch could
// duplicate it. publish reads the release back; start asks the user to check
// Actions.
func (c *githubClient) send(req *http.Request, retry bool) (*http.Response, error) {
	hc := http.Client{CheckRedirect: func(next *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("stopped after %d redirects", maxRedirects)
		}
		return c.checkOrigin(next.URL)
	}}
	if retry {
		hc.Transport = &roundtrippers.Retry{Transport: http.DefaultTransport, Policy: &retryPolicy{roundtrippers.DefaultRetryPolicy}}
	}
	resp, err := hc.Do(req) // #nosec G704 -- checkOrigin limits requests and redirects to this client's GitHub hosts.
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	var e githubMessage
	if json.UnmarshalRead(io.LimitReader(resp.Body, maxReadSize), &e) != nil || e.Message == "" {
		e.Message = http.StatusText(resp.StatusCode)
	}
	return nil, fmt.Errorf("%s %s: HTTP %d: %s", req.Method, req.URL.Redacted(), resp.StatusCode, e.Message)
}

// decode streams a JSON response into out and closes its body.
func decode(resp *http.Response, out any) error {
	err := json.UnmarshalRead(resp.Body, out)
	if err := errors.Join(err, resp.Body.Close()); err != nil {
		return fmt.Errorf("read %s: %w", resp.Request.URL.Redacted(), err)
	}
	return nil
}

// githubToken returns the first token from the environment variables vars,
// gh, or Git's credential helpers.
func githubToken(ctx context.Context, host string, vars []string) string {
	for _, name := range vars {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v
		}
	}
	// gh prints expiry warnings to stderr; a missing gh or login falls through.
	if data, err := exec.CommandContext(ctx, "gh", "auth", "token", "--hostname", host).Output(); err == nil {
		if v := strings.TrimSpace(string(data)); v != "" {
			return v
		}
	}
	// Keep the user's credential helpers, unlike gitEnvironment, but never prompt.
	cmd := exec.CommandContext(ctx, "git", "-c", "credential.interactive=false", "credential", "fill")
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "SSH_ASKPASS=")
	cmd.Stdin = strings.NewReader("protocol=https\nhost=" + host + "\n\n")
	data, err := cmd.Output()
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "password="); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// nextPage returns the rel="next" target of a Link header.
func nextPage(link string) string {
	for part := range strings.SplitSeq(link, ",") {
		target, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		for param := range strings.SplitSeq(params, ";") {
			if strings.TrimSpace(param) == `rel="next"` {
				return strings.Trim(strings.TrimSpace(target), "<>")
			}
		}
	}
	return ""
}

// retryPolicy measures MaxDuration from the end of each failed attempt, not
// from the first one, so the transfer time of a large upload does not use up
// the budget; MaxDuration bounds each wait and MaxTryCount the attempts.
//
// It does not retry a 429 without Retry-After: GitHub asks clients to wait
// for x-ratelimit-reset or at least one minute, longer than MaxDuration.
type retryPolicy struct {
	roundtrippers.ExponentialBackoff
}

func (p *retryPolicy) ShouldRetry(req *http.Request, _ time.Time, try int, err error, resp *http.Response) bool {
	if resp != nil && resp.StatusCode == http.StatusTooManyRequests && resp.Header.Get("Retry-After") == "" {
		return false
	}
	return p.ExponentialBackoff.ShouldRetry(req, time.Now(), try, err, resp)
}

func (p *retryPolicy) Backoff(_ time.Time, try int, resp *http.Response) (time.Duration, bool) {
	return p.ExponentialBackoff.Backoff(time.Now(), try, resp)
}

type graphqlRequest struct {
	Query     string            `json:"query"`
	Variables map[string]string `json:"variables"`
}

type graphqlResponse struct {
	Data   jsontext.Value  `json:"data"`
	Errors []githubMessage `json:"errors"`
}

// githubMessage is a REST error body or a GraphQL error.
type githubMessage struct {
	Message string `json:"message"`
}
