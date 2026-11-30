package main

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

type releaseNotes struct {
	body     []byte
	docs     []byte
	template []byte
}

// These spellings are easy to mistake for the private queue. Other public
// section names remain the author's choice.
var docsHeading = regexp.MustCompile(`(?i)^(documentation|docs?)[[:space:]_-]*updates?[:.]?$`)

// parseNotes keeps the original Markdown for the release body and the guide
// queue. Only headings directly inside the document can delimit a section.
func parseNotes(src []byte) (releaseNotes, error) {
	if !utf8.Valid(src) || bytes.IndexByte(src, 0) >= 0 {
		return releaseNotes{}, errors.New("release notes must be UTF-8 text")
	}
	title, markdown, _ := bytes.Cut(src, []byte("\n"))
	title = bytes.TrimPrefix(title, []byte("\xef\xbb\xbf"))
	phrase, pending := strings.CutPrefix(strings.TrimRight(string(title), " \t\r"), "# Pending ")
	if !pending || (phrase != "release notes" && !strings.HasSuffix(phrase, " release notes")) {
		return releaseNotes{}, errors.New("start the file with '# Pending release notes' or '# Pending <project> release notes'")
	}
	doc := goldmark.DefaultParser().Parse(text.NewReader(markdown))
	const queue = "Documentation updates"
	bodyEnd := len(markdown)
	var guide []byte
	var sections []string
	section := ""
	content := false
	for n := doc.FirstChild(); n != nil; n = n.NextSibling() {
		h, ok := n.(*ast.Heading)
		if !ok {
			// With the space after the hashes missing, Markdown parses the
			// queue heading as a paragraph and would publish its contents.
			if para, ok := n.(*ast.Paragraph); ok {
				for i := range para.Lines().Len() {
					seg := para.Lines().At(i)
					line := strings.TrimSpace(string(seg.Value(markdown)))
					if name := strings.TrimLeft(line, "#"); name != line && docsHeading.MatchString(name) {
						return releaseNotes{}, fmt.Errorf("use '## %s' for the documentation queue", queue)
					}
				}
			}
			content = content || hasNoteContent(n, markdown)
			continue
		}
		if h.Level == 1 {
			return releaseNotes{}, errors.New("the pending title must be the only level-one heading")
		}
		if h.Lines().Len() == 0 {
			return releaseNotes{}, errors.New("give each heading a name")
		}
		seg := h.Lines().At(0)
		name := string(bytes.TrimSpace(seg.Value(markdown)))
		if docsHeading.MatchString(name) && (name != queue || h.Level != 2) {
			return releaseNotes{}, fmt.Errorf("use '## %s' for the documentation queue", queue)
		}
		if h.Level != 2 {
			continue
		}
		first := bytes.LastIndexByte(markdown[:seg.Start], '\n') + 1
		marker := strings.TrimSpace(string(markdown[first:seg.Start]))
		if marker != "##" || h.Lines().Len() != 1 {
			return releaseNotes{}, errors.New("start each section heading with '## '")
		}
		for child := h.FirstChild(); child != nil; child = child.NextSibling() {
			if _, plain := child.(*ast.Text); !plain {
				return releaseNotes{}, errors.New("use plain text for section names")
			}
		}
		key := strings.ToLower(strings.Join(strings.Fields(name), " "))
		if slices.Contains(sections, key) {
			return releaseNotes{}, fmt.Errorf("duplicate section %q", name)
		}
		if section == queue {
			return releaseNotes{}, errors.New("put Documentation updates after all public sections")
		}
		if !content && section != "" {
			return releaseNotes{}, fmt.Errorf("add release notes to empty section %q", section)
		}
		if name == queue {
			if !content {
				return releaseNotes{}, errors.New("add public release notes before the documentation updates")
			}
			bodyEnd = first
			_, guide, _ = bytes.Cut(markdown[first:], []byte("\n"))
		}
		sections = append(sections, key)
		section, content = name, false
	}
	if !content {
		if section != "" {
			return releaseNotes{}, fmt.Errorf("add release notes to empty section %q", section)
		}
		return releaseNotes{}, errors.New("add public release notes below the pending title")
	}
	return releaseNotes{
		body:     bytes.Trim(markdown[:bodyEnd], "\r\n"),
		docs:     bytes.Trim(guide, "\r\n"),
		template: src[:len(src)-len(markdown)],
	}, nil
}

// Empty lists, section headings and authoring comments do not supply a note.
func hasNoteContent(n ast.Node, src []byte) bool {
	switch v := n.(type) {
	case *ast.Text:
		return len(bytes.TrimSpace(v.Value(src))) != 0
	case *ast.String:
		return len(bytes.TrimSpace(v.Value)) != 0
	case *ast.Image:
		return true
	case *ast.HTMLBlock:
		return v.HTMLBlockType != ast.HTMLBlockType2
	case *ast.FencedCodeBlock, *ast.CodeBlock:
		return len(bytes.TrimSpace(n.Lines().Value(src))) != 0
	}
	for child := n.FirstChild(); child != nil; child = child.NextSibling() {
		if hasNoteContent(child, src) {
			return true
		}
	}
	return false
}
