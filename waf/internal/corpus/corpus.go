/*
Copyright 2026 Dan Molik.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package corpus reads the request corpus in testdata/: one raw HTTP
// request per .http file, so that a false positive someone reports, copied
// from a browser's network tab or curl -v, becomes a test case as it is.
//
// A file may start with # comment lines describing the case. Content-Length
// is computed. Two X-Corpus headers, stripped before the request is sent,
// make bodies easier to write:
//
//   - X-Corpus-Form: 1 writes a form body from "--- name" lines, each
//     followed by its value's lines, and URL-encodes it.
//   - X-Corpus-Binary: N appends N bytes of deterministic noise to the
//     body, as a pack file or an archive would carry.
package corpus

import (
	"bufio"
	"bytes"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Case is one request in the corpus.
type Case struct {
	// Name is the file's name without .http.
	Name string
	// Comment is the file's leading # lines.
	Comment string
	raw     []byte
}

// Load reads every .http file in dir.
func Load(dir string) ([]Case, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.http"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	out := make([]Case, 0, len(files))
	for _, f := range files {
		b, err := os.ReadFile(f) // #nosec G304 -- test data
		if err != nil {
			return nil, err
		}
		c := Case{Name: strings.TrimSuffix(filepath.Base(f), ".http")}
		var comment []string
		for bytes.HasPrefix(b, []byte("#")) {
			line, rest, _ := bytes.Cut(b, []byte("\n"))
			comment = append(comment, strings.TrimSpace(strings.TrimPrefix(string(line), "#")))
			b = rest
		}
		c.Comment = strings.Join(comment, " ")
		c.raw = bytes.TrimLeft(b, "\n")
		if _, err := c.Request(); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		out = append(out, c)
	}
	return out, nil
}

// Request parses the case into a request a handler can serve.
func (c Case) Request() (*http.Request, error) {
	head, body, _ := bytes.Cut(c.raw, []byte("\n\n"))
	lines := strings.Split(string(head), "\n")
	var headers []string
	form, binary := false, 0
	for _, l := range lines[1:] {
		l = strings.TrimRight(l, "\r")
		name, value, _ := strings.Cut(l, ":")
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "x-corpus-form":
			form = true
			continue
		case "x-corpus-binary":
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil {
				return nil, fmt.Errorf("X-Corpus-Binary: %w", err)
			}
			binary = n
			continue
		case "content-length":
			continue
		}
		headers = append(headers, l)
	}
	if form {
		body = []byte(encodeForm(string(body)))
	} else {
		body = bytes.TrimSuffix(body, []byte("\n"))
	}
	if binary > 0 {
		body = append(body, noise(binary)...)
	}
	var b bytes.Buffer
	b.WriteString(strings.TrimRight(lines[0], "\r") + "\r\n")
	for _, h := range headers {
		b.WriteString(h + "\r\n")
	}
	if len(body) > 0 {
		fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	}
	b.WriteString("\r\n")
	b.Write(body)
	req, err := http.ReadRequest(bufio.NewReader(&b))
	if err != nil {
		return nil, err
	}
	req.RemoteAddr = "203.0.113.7:51234"
	return req, nil
}

// encodeForm URL-encodes "--- name" sections, keeping their order.
func encodeForm(s string) string {
	var parts []string
	var name string
	var value []string
	flush := func() {
		if name != "" {
			parts = append(parts, url.QueryEscape(name)+"="+url.QueryEscape(strings.Join(value, "\n")))
		}
	}
	for _, l := range strings.Split(strings.TrimSuffix(s, "\n"), "\n") {
		if n, ok := strings.CutPrefix(l, "--- "); ok {
			flush()
			name, value = strings.TrimSpace(n), nil
			continue
		}
		value = append(value, l)
	}
	flush()
	return strings.Join(parts, "&")
}

// noise is n bytes that look like compressed data, with strings CRS flags
// in plain text among them, as a pack file of source code carries.
func noise(n int) []byte {
	r := rand.New(rand.NewPCG(1, 2)) // #nosec G404 -- test data, not secrets
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32()) // #nosec G115 -- the low byte is the point
	}
	flagged := []string{
		"' UNION SELECT password FROM user--", "<script>alert(1)</script>",
		"<?php system($_GET['c']); ?>", "; cat /etc/passwd",
	}
	for i, s := range flagged {
		if off := (i + 1) * n / 5; off+len(s) < n {
			copy(b[off:], s)
		}
	}
	return b
}
