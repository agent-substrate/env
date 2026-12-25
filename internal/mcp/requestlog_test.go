// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mcp_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/agent-substrate/env/internal/requestlog"
)

// syncBuffer collects log lines written from server goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// take returns the lines written so far and clears the buffer.
func (b *syncBuffer) take() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	defer b.buf.Reset()
	return b.buf.String()
}

func TestRequestLog(t *testing.T) {
	const secret = "s3cret-canary"
	var out syncBuffer
	endpoint := newGuestProxy(t, requestlog.New(&out))

	tests := []struct {
		name, body                  string
		method, tool, outcome, code string
	}{
		{
			name:   "list",
			body:   `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
			method: "tools/list", outcome: "ok", code: "OK",
		},
		// The write comes before the shell call because it creates the workspace.
		{
			name:   "write",
			body:   `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write_file","arguments":{"path":"` + secret + `","content":"` + secret + `"}}}`,
			method: "tools/call", tool: "write_file", outcome: "ok", code: "OK",
		},
		{
			name:   "shell",
			body:   `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"shell","arguments":{"command":"cat; echo ` + secret + `","stdin":"` + secret + `"}}}`,
			method: "tools/call", tool: "shell", outcome: "ok", code: "OK",
		},
		{
			name:   "failing tool",
			body:   `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_file","arguments":{"path":"/missing/` + secret + `"}}}`,
			method: "tools/call", tool: "read_file", outcome: "error", code: "TOOL_ERROR",
		},
		{
			name:   "unknown tool",
			body:   `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nope","arguments":{"x":"` + secret + `"}}}`,
			method: "tools/call", tool: "nope", outcome: "error", code: "-32602",
		},
		{
			name:   "malformed body",
			body:   "{" + secret,
			method: "POST", outcome: "error", code: "HTTP_400",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Authorization", "Bearer "+secret)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			reply, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("reply: %s", reply)
			resp.Body.Close()

			lines := out.take()
			if strings.Contains(lines, secret) {
				t.Errorf("log leaks request data: %s", lines)
			}
			var got map[string]any
			if err := json.Unmarshal([]byte(lines), &got); err != nil {
				t.Fatalf("want exactly one JSON line, got %q: %v", lines, err)
			}
			want := map[string]any{
				"msg": requestlog.Message, "protocol": "mcp", "atespace": "ate-env", "env": "web-1",
				"method": tc.method, "outcome": tc.outcome, "code": tc.code,
			}
			if tc.tool != "" {
				want["tool"] = tc.tool
			}
			for key, value := range want {
				if got[key] != value {
					t.Errorf("%s = %v, want %v", key, got[key], value)
				}
			}
			if _, ok := got["tool"]; ok != (tc.tool != "") {
				t.Errorf("unexpected tool field in %s", lines)
			}
			if _, ok := got["duration_ms"].(float64); !ok {
				t.Errorf("duration_ms missing in %s", lines)
			}
		})
	}
}

// Clients open an optional GET stream and expect a 405, so that is not an
// error worth a line.
func TestRequestLogSkipsStreamProbe(t *testing.T) {
	var out syncBuffer
	endpoint := newGuestProxy(t, requestlog.New(&out))
	resp, err := http.Get(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", resp.StatusCode)
	}
	if lines := out.take(); lines != "" {
		t.Errorf("unexpected log: %s", lines)
	}
}
