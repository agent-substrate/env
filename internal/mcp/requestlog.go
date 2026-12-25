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

package mcp

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/agent-substrate/env/internal/ate"
	"github.com/agent-substrate/env/internal/requestlog"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc/status"
)

// codeToolError marks a tool call that ran and reported failure (isError).
const codeToolError = "TOOL_ERROR"

// recordedKey holds an *atomic.Bool in the request context, set once the
// middleware has recorded a call from that HTTP request.
type recordedKey struct{}

// logCalls returns middleware that records each MCP method call made to the
// environment.
func logCalls(logger *requestlog.Logger, atespace, id string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if recorded, ok := ctx.Value(recordedKey{}).(*atomic.Bool); ok {
				recorded.Store(true)
			}
			start := time.Now()
			result, err := next(ctx, method, req)
			entry := requestlog.Entry{
				Protocol: requestlog.ProtocolMCP,
				Atespace: atespace,
				Env:      id,
				Method:   method,
				Code:     callCode(result, err),
				Duration: time.Since(start),
			}
			if call, ok := req.(*mcp.CallToolRequest); ok && call.Params != nil {
				entry.Tool = call.Params.Name
			}
			logger.Record(entry)
			return result, err
		}
	}
}

// callCode reduces the end of a call to a code. Error text stays out of it.
func callCode(result mcp.Result, err error) string {
	if err != nil {
		var rpcErr *jsonrpc.Error
		if errors.As(err, &rpcErr) {
			return strconv.FormatInt(rpcErr.Code, 10)
		}
		return status.FromContextError(err).Code().String()
	}
	if call, ok := result.(*mcp.CallToolResult); ok && call != nil && call.IsError {
		return codeToolError
	}
	return requestlog.CodeOK
}

// logRejections records requests that the MCP library turns away over HTTP
// before any method runs, such as a malformed body. A 405 is left out:
// clients routinely probe for the optional GET stream and expect it.
func logRejections(logger *requestlog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		recorded := new(atomic.Bool)
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), recordedKey{}, recorded)))
		if recorded.Load() || rec.status < http.StatusBadRequest || rec.status == http.StatusMethodNotAllowed {
			return
		}
		id, atespace := target(r)
		logger.Record(requestlog.Entry{
			Protocol: requestlog.ProtocolMCP,
			Atespace: atespace,
			Env:      id,
			Method:   r.Method,
			Code:     "HTTP_" + strconv.Itoa(rec.status),
			Duration: time.Since(start),
		})
	})
}

// target reads the environment an MCP request names from its URL.
func target(r *http.Request) (id, atespace string) {
	atespace = r.URL.Query().Get("atespace")
	if atespace == "" {
		atespace = ate.DefaultAtespace
	}
	return r.PathValue("id"), atespace
}

// statusRecorder notes the response status and otherwise stays out of the way.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 && code >= http.StatusOK {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

// Flush keeps streamed responses flowing for callers that look for an
// http.Flusher.
func (r *statusRecorder) Flush() {
	_ = http.NewResponseController(r.ResponseWriter).Flush()
}

// Unwrap lets http.ResponseController reach the original writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
