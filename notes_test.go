package main

import (
	"strings"
	"testing"
)

func TestSplitNotes(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		t.Run("keep public examples and nested headings", func(t *testing.T) {
			body := "## Using the CLI\n\n~~~md\n## Documentation updates\n~~~\n\n> ## Documentation updates\n\n- A list\n\n  ## Documentation updates"
			docs := "Change the guide.\n\n### Screenshots\n\nRetake the setup screen."
			input := "# Pending release notes\n\n" + body + "\n\n## Documentation updates ##\n\n" + docs + "\n"
			got, queue, err := splitNotes([]byte(input))
			if err != nil || string(got) != body || string(queue) != docs {
				t.Fatalf("public %q, queue %q, error %v", got, queue, err)
			}
		})
		t.Run("strip BOM and preserve CRLF", func(t *testing.T) {
			body := "## Upgrading\r\n\r\n- Use the streaming hook."
			input := "\ufeff# Pending genai release notes\r\n\r\n" + body + "\r\n"
			got, queue, err := splitNotes([]byte(input))
			if err != nil || string(got) != body || len(queue) != 0 {
				t.Fatalf("public %q, queue %q, error %v", got, queue, err)
			}
		})
	})
	t.Run("error", func(t *testing.T) {
		for _, tc := range []struct {
			name, notes, want string
		}{
			{"docs only", "## Documentation updates\n\n- Change the guide.", "add public release notes"},
			{"empty template", "## Features\n\n<!-- Add a bullet here. -->", "add public release notes"},
			{"docs in the middle", "Public.\n\n## Documentation updates\n\nQueued.\n\n## Fixes\n\n- Another public fix.", "after all public sections"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, _, err := splitNotes([]byte("# Pending release notes\n\n" + tc.notes))
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error %v, want %q", err, tc.want)
				}
			})
		}
	})
}
