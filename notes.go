package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

type releaseNotes struct {
	body     []byte
	docs     []byte
	template []byte
	breaking bool
}

const notesFile = "RELEASE_NOTES.md"

func checkNotes() error {
	file, err := os.Open(notesFile)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	src, err := io.ReadAll(io.LimitReader(file, maxReadSize+1))
	if err != nil {
		return err
	}
	if len(src) > maxReadSize {
		return fmt.Errorf("%s exceeds %d bytes", notesFile, maxReadSize)
	}
	_, err = parseNotes(src)
	return err
}

// These spellings are easy to mistake for the private queue. Other public
// section names remain the author's choice.
var docsHeading = regexp.MustCompile(`(?i)^(documentation|docs?)[[:space:]_-]*updates?[:.]?$`)

// A Breaking changes section declares the release breaking, which moves the
// version proposed by the preview to the next minor on a v0 baseline and to
// the next major above it.
var breakingHeading = regexp.MustCompile(`(?i)^breaking[[:space:]_-]*changes?[:.]?$`)

// parseNotes keeps the original Markdown for the release body and the guide
// queue. Only headings directly inside the document can delimit a section.
func parseNotes(src []byte) (releaseNotes, error) {
	lineNum := 0
	for line := range bytes.Lines(src) {
		lineNum++
		if !utf8.Valid(line) || bytes.IndexByte(line, 0) >= 0 {
			return releaseNotes{}, fmt.Errorf("%s:%d: write release notes as UTF-8 text without NUL bytes", notesFile, lineNum)
		}
	}
	title, markdown, _ := bytes.Cut(src, []byte("\n"))
	title = bytes.TrimPrefix(title, []byte("\xef\xbb\xbf"))
	phrase, pending := strings.CutPrefix(strings.TrimRight(string(title), " \t\r"), "# Pending ")
	if !pending || (phrase != "release notes" && !strings.HasSuffix(phrase, " release notes")) {
		return releaseNotes{}, fmt.Errorf("%s:1: start the file with '# Pending release notes' or '# Pending <project> release notes'", notesFile)
	}
	template := src[:len(src)-len(markdown)]
	// Goldmark offsets are relative to the Markdown following the title.
	at := func(pos int, message string) error {
		line := 2 + bytes.Count(markdown[:pos], []byte{'\n'})
		return fmt.Errorf("%s:%d: %s", notesFile, line, message)
	}
	doc := goldmark.DefaultParser().Parse(text.NewReader(markdown))
	const queue = "Documentation updates"
	bodyEnd := len(markdown)
	var guide []byte
	var sections []string
	section := ""
	sectionPos := 0
	content := false
	breaking := false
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
						return releaseNotes{}, at(seg.Start, "use '## Documentation updates' for the documentation queue")
					}
				}
			}
			content = content || hasNoteContent(n, markdown)
			continue
		}
		if h.Level == 1 {
			return releaseNotes{}, at(h.Pos(), "the pending title must be the only level-one heading")
		}
		if h.Lines().Len() == 0 {
			return releaseNotes{}, at(h.Pos(), "give each heading a name")
		}
		seg := h.Lines().At(0)
		name := string(bytes.TrimSpace(seg.Value(markdown)))
		if docsHeading.MatchString(name) && (name != queue || h.Level != 2) {
			return releaseNotes{}, at(seg.Start, "use '## Documentation updates' for the documentation queue")
		}
		if h.Level != 2 {
			continue
		}
		first := bytes.LastIndexByte(markdown[:seg.Start], '\n') + 1
		marker := strings.TrimSpace(string(markdown[first:seg.Start]))
		if marker != "##" || h.Lines().Len() != 1 {
			return releaseNotes{}, at(h.Pos(), "start each section heading with '## '")
		}
		for child := h.FirstChild(); child != nil; child = child.NextSibling() {
			if _, plain := child.(*ast.Text); !plain {
				return releaseNotes{}, at(h.Pos(), "use plain text for section names")
			}
		}
		key := strings.ToLower(strings.Join(strings.Fields(name), " "))
		if slices.Contains(sections, key) {
			return releaseNotes{}, at(h.Pos(), fmt.Sprintf("duplicate section %q", name))
		}
		if section == queue {
			return releaseNotes{}, at(h.Pos(), "put Documentation updates after all public sections")
		}
		if !content && section != "" {
			return releaseNotes{}, at(sectionPos, fmt.Sprintf("add release notes to empty section %q", section))
		}
		if name == queue {
			if !content {
				return releaseNotes{}, at(h.Pos(), "add public release notes before the documentation updates")
			}
			bodyEnd = first
			_, guide, _ = bytes.Cut(markdown[first:], []byte("\n"))
		}
		if breakingHeading.MatchString(name) {
			breaking = true
		}
		sections = append(sections, key)
		section, sectionPos, content = name, h.Pos(), false
	}
	if !content {
		if section != "" {
			return releaseNotes{}, at(sectionPos, fmt.Sprintf("add release notes to empty section %q", section))
		}
		first := bytes.IndexFunc(markdown, func(r rune) bool { return !unicode.IsSpace(r) })
		if first < 0 {
			return releaseNotes{template: template}, nil
		}
		return releaseNotes{}, at(first, "remove placeholder content to leave the pending title alone, or add public release notes")
	}
	return releaseNotes{
		body:     bytes.Trim(markdown[:bodyEnd], "\r\n"),
		docs:     bytes.Trim(guide, "\r\n"),
		template: template,
		breaking: breaking,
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
