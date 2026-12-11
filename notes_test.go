package main

import (
	"strings"
	"testing"
)

func TestParseNotes(t *testing.T) {
	t.Parallel()

	const title = "# Pending release notes\n"
	const example = "## Using the CLI\n\n~~~md\n## Documentation updates\n~~~\n\n> ## Documentation updates\n\n- A list\n\n  ## Documentation updates"
	const queue = "Change the guide.\n\n### Screenshots\n\nRetake the setup screen."
	const crlf = "\ufeff# Pending Go Mode release notes\r\n"
	t.Run("valid", func(t *testing.T) {
		t.Parallel()

		t.Run("punctuated plain section title", func(t *testing.T) {
			t.Parallel()

			const body = "## Breaking changes!\n\n- An API has moved."
			got, err := parseNotes([]byte("# Pending release notes\n\n" + body))
			if err != nil || string(got.body) != body || got.breaking {
				t.Fatalf("body %q, breaking %v, error %v", got.body, got.breaking, err)
			}
		})
		t.Run("breaking changes section", func(t *testing.T) {
			t.Parallel()

			got, err := parseNotes([]byte("# Pending release notes\n\n## Breaking changes\n\n- An API has moved.\n\n## Documentation updates\n- Guide.\n"))
			if err != nil || !got.breaking {
				t.Fatalf("breaking %v, error %v", got.breaking, err)
			}
		})
		for _, tc := range []struct{ name, input, body, docs, template string }{
			{"empty template", title, "", "", title},
			{"nested examples", title + "\n" + example + "\n\n## Documentation updates ##\n\n" + queue + "\n", example, queue, title},
			{"BOM and CRLF", crlf + "\r\n## Upgrading\r\n\r\n- First\r\n  second.\r\n", "## Upgrading\r\n\r\n- First\r\n  second.", "", crlf},
			{"unsectioned release CLI notes", title + "\n- Install the release tool.\n  Use it from the product checkout.\n", "- Install the release tool.\n  Use it from the product checkout.", "", title},
			{"no final newline", title + "\nAn update.", "An update.", "", title},
			{"public introduction and sections", title + "\nHighlights.\n\n## Fixes\n\n- Made it work.\n", "Highlights.\n\n## Fixes\n\n- Made it work.", "", title},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				got, err := parseNotes([]byte(tc.input))
				if err != nil {
					t.Fatal(err)
				}
				if string(got.body) != tc.body || string(got.docs) != tc.docs || string(got.template) != tc.template {
					t.Fatalf("got public %q, queue %q, template %q", got.body, got.docs, got.template)
				}
			})
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct{ name, input, want string }{
			{"invalid UTF-8", title + "\n- \xff", "UTF-8"},
			{"binary", title + "- \x00", "UTF-8"},
			{"no title", "## Features\n- Faster.", "start the file"},
			{"blank before title", "\n" + title + "- Faster.", "start the file"},
			{"wrong title", "# Release notes\n\n- Faster.", "start the file"},
			{"two titles", title + "\nFirst.\n\n# New notes\n- More.", "only level-one heading"},
			{"empty heading", title + "##\nText.", "give each heading a name"},
			{"comment only", title + "<!-- Add a bullet. -->", "add public release notes"},
			{"empty list", title + "## Fixes\n-\n", "empty section"},
			{"nested comment only", title + "## Fixes\n- <!-- Add a bullet. -->", "empty section"},
			{"section headings only", title + "## Fixes\n### Linux\n", "empty section"},
			{"empty section followed by another", title + "## Fixes\n\n## Features\n- Faster.", "empty section"},
			{"duplicate sections", title + "## New features\nFirst.\n\n## New  Features\nOther.", "duplicate section"},
			{"setext section", title + "Fixes\n-----\n- Faster.", "start each section"},
			{"docs only", title + "## Documentation updates\n- Change the guide.", "add public release notes"},
			{"docs in middle", title + "Public.\n\n## Documentation updates\nQueued.\n\n## Fixes\n- More.", "after all public sections"},
			{"docs repeated", title + "Public.\n\n## Documentation updates\nQueued.\n\n## Documentation updates\nExtra.", "duplicate section"},
			{"docs empty", title + "Public.\n\n## Documentation updates\n<!-- TODO -->", "empty section"},
			{"docs wrong case", title + "Public.\n\n## documentation Updates\n- Private.", "use '## Documentation updates'"},
			{"docs singular", title + "Public.\n\n## Docs Update\n- Private.", "use '## Documentation updates'"},
			{"docs missing marker space", title + "Public.\n##Documentation updates\n- Private.", "use '## Documentation updates'"},
			{"docs whitespace", title + "Public.\n\n## Documentation  updates\n- Private.", "use '## Documentation updates'"},
			{"docs wrong level", title + "Public.\n\n### Documentation updates\n- Private.", "use '## Documentation updates'"},
			{"formatted section", title + "Public.\n\n## **Documentation updates**\n- Private.", "plain text"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				_, err := parseNotes([]byte(tc.input))
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error = %v, want %q", err, tc.want)
				}
			})
		}
	})
}
