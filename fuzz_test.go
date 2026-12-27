package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

func FuzzTokens(f *testing.F) {
	for _, s := range []string{"ERR-4012", "parseOrderBook()", "Η απόφαση της ομάδας", "a_b/c.d:e", "\xff\x00İ"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		seen := map[string]bool{}
		for _, tok := range Tokens(s) {
			if seen[tok] || !utf8.ValidString(tok) || utf8.RuneCountInString(tok) < 2 || strings.ContainsFunc(tok, unicode.IsSpace) {
				t.Errorf("Tokens(%q) gave a bad token %q", s, tok)
			}
			seen[tok] = true
		}
	})
}

func FuzzReadReply(f *testing.F) {
	for _, s := range []string{"+OK\r\n", "-ERR no\r\n", ":42\r\n", "$3\r\nabc\r\n", "$-1\r\n", "*2\r\n:1\r\n$1\r\nx\r\n",
		"$9223372036854775807\r\n", "*9223372036854775807\r\n"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(_ *testing.T, b []byte) {
		_, _ = readReply(bufio.NewReader(bytes.NewReader(b))) // must not panic or exhaust memory
	})
}

// FuzzHandle feeds the MCP server arbitrary lines. Its store is unreachable, so
// tool calls that need one must fail cleanly.
func FuzzHandle(f *testing.F) {
	for _, s := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","id":"a","method":"tools/call","params":{"name":"recall","arguments":{"query":"x","limit":-1}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"remember","arguments":{"text":"x","kind":"fact","supersedes":[""]}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":null}`,
		`{"method":"notifications/initialized"}`, `[]`, `null`,
	} {
		f.Add([]byte(s))
	}
	r, err := NewRedis("redis://127.0.0.1:1")
	if err != nil {
		f.Fatal(err)
	}
	srv := &Server{Store: &Store{R: r, E: NewEmbedder("http://127.0.0.1:1", "fake")}, Project: "p"}
	f.Fuzz(func(t *testing.T, line []byte) {
		resp := srv.handle(context.Background(), line)
		if resp == nil {
			return
		}
		out, err := json.Marshal(resp)
		if err != nil || bytes.ContainsRune(out, '\n') {
			t.Errorf("reply to %q is not one line of JSON: %q %v", line, out, err)
		}
		if (resp.Result == nil) == (resp.Error == nil) {
			t.Errorf("reply to %q must have a result or an error: %s", line, out)
		}
	})
}
