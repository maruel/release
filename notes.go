package main

import (
	"bytes"
	"errors"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// splitNotes preserves Markdown source. Only a top-level section can delimit
// the guide edits: the same text in a quoted example or code block is public.
func splitNotes(src []byte) ([]byte, []byte, error) {
	src = bytes.TrimPrefix(src, []byte("\xef\xbb\xbf"))
	doc := goldmark.DefaultParser().Parse(text.NewReader(src))
	start, end := 0, len(src)
	var docs []byte
	hasBody := false
	for n := doc.FirstChild(); n != nil; n = n.NextSibling() {
		h, ok := n.(*ast.Heading)
		if !ok {
			if block, ok := n.(*ast.HTMLBlock); ok && block.HTMLBlockType == ast.HTMLBlockType2 {
				continue // An authoring comment alone is not a release note.
			}
			if docs == nil {
				hasBody = true
			}
			continue
		}
		if docs != nil && h.Level <= 2 {
			return nil, nil, errors.New("put Documentation updates after all public sections")
		}
		if h.Lines().Len() == 0 {
			continue
		}
		seg := h.Lines().At(0)
		lineStart := bytes.LastIndexByte(src[:seg.Start], '\n') + 1
		line, _, _ := bytes.Cut(src[lineStart:], []byte("\n"))
		title := strings.TrimSpace(string(line))
		next := min(lineStart+len(line)+1, len(src))
		switch {
		case n == doc.FirstChild() && h.Level == 1 && strings.HasPrefix(title, "# Pending "):
			start = next
		case h.Level == 2 && strings.HasPrefix(title, "##") && string(bytes.TrimSpace(seg.Value(src))) == "Documentation updates":
			end = lineStart
			docs = src[next:]
		}
	}
	if !hasBody {
		return nil, nil, errors.New("add public release notes before the documentation updates")
	}
	return bytes.Trim(src[start:end], "\r\n"), bytes.Trim(docs, "\r\n"), nil
}
