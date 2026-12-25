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

// Package requestlog writes one structured line per request served by
// ate-env-api, over gRPC or MCP.
//
// A line says who was asked for what, how it ended and how long it took. It
// never carries commands, tool arguments, file paths or contents, process
// output, headers or error text, because any of those can hold secrets.
package requestlog

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/agent-substrate/env/internal/ate"
	ateenvv1alpha "github.com/agent-substrate/env/proto/ateenv/v1alpha"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Message is the msg field of every line, for readers to select on.
const Message = "ate-env-api request"

// Protocols a request can arrive over.
const (
	ProtocolGRPC = "grpc"
	ProtocolMCP  = "mcp"
)

// CodeOK is the code of a request that succeeded, whatever its protocol.
const CodeOK = "OK"

// maxValue bounds each logged string in bytes. Names, methods and tools all
// come from the caller. Substrate names are at most 63 characters.
const maxValue = 128

// Entry describes one finished request.
type Entry struct {
	Protocol string
	Atespace string
	Env      string
	Method   string
	// Tool is the tool an MCP tools/call named. Empty for everything else.
	Tool string
	// Code is CodeOK, or a short machine-readable reason for the failure.
	// It must never hold error text.
	Code     string
	Duration time.Duration
}

// Logger writes entries as JSON lines. A nil Logger discards them.
type Logger struct {
	log *slog.Logger
}

// New returns a Logger writing to w.
func New(w io.Writer) *Logger {
	return &Logger{log: slog.New(slog.NewJSONHandler(w, nil))}
}

// Record writes one entry. A failed write is dropped: logging must not fail
// the request it describes.
func (l *Logger) Record(e Entry) {
	if l == nil {
		return
	}
	atespace := e.Atespace
	if atespace == "" {
		atespace = ate.DefaultAtespace
	}
	outcome := "ok"
	if e.Code != CodeOK {
		outcome = "error"
	}
	attrs := []slog.Attr{
		slog.String("protocol", e.Protocol),
		slog.String("atespace", clip(atespace)),
		slog.String("env", clip(e.Env)),
		slog.String("method", clip(e.Method)),
	}
	if e.Tool != "" {
		attrs = append(attrs, slog.String("tool", clip(e.Tool)))
	}
	attrs = append(attrs,
		slog.String("outcome", outcome),
		slog.String("code", e.Code),
		slog.Float64("duration_ms", float64(e.Duration.Microseconds())/1000),
	)
	l.log.LogAttrs(context.Background(), slog.LevelInfo, Message, attrs...)
}

func clip(s string) string {
	if len(s) > maxValue {
		s = s[:maxValue]
	}
	return strings.ToValidUTF8(s, "")
}

// UnaryServerInterceptor records each unary call once its handler returns.
func (l *Logger) UnaryServerInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := handler(ctx, req)
		env, atespace := requestTarget(ctx, req)
		l.recordRPC(info.FullMethod, env, atespace, err, start)
		return resp, err
	}
}

// StreamServerInterceptor records each streaming call once the stream ends.
// It passes the stream through untouched, so messages are not delayed.
func (l *Logger) StreamServerInterceptor() grpc.StreamServerInterceptor {
	return func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		start := time.Now()
		err := handler(srv, stream)
		env, atespace := metadataTarget(stream.Context())
		l.recordRPC(info.FullMethod, env, atespace, err, start)
		return err
	}
}

func (l *Logger) recordRPC(fullMethod, env, atespace string, err error, start time.Time) {
	l.Record(Entry{
		Protocol: ProtocolGRPC,
		Atespace: atespace,
		Env:      env,
		// "/ateenv.v1alpha.ProcessService/StartProcess" to "ProcessService/StartProcess".
		Method:   strings.TrimPrefix(fullMethod, "/ateenv.v1alpha."),
		Code:     rpcCode(err).String(),
		Duration: time.Since(start),
	})
}

// rpcCode is the code the gRPC server sends for err.
func rpcCode(err error) codes.Code {
	if st, ok := status.FromError(err); ok {
		return st.Code()
	}
	return status.FromContextError(err).Code()
}

// requestTarget finds the environment a unary call is about: in the message
// for EnvironmentService, in the metadata for calls proxied to a guest.
func requestTarget(ctx context.Context, req any) (env, atespace string) {
	msg, ok := req.(interface {
		GetId() string
		GetAtespace() string
	})
	if !ok {
		return metadataTarget(ctx)
	}
	atespace = msg.GetAtespace()
	if create, ok := req.(*ateenvv1alpha.CreateEnvironmentRequest); ok && atespace == "" {
		atespace = create.GetTemplate().GetAtespace()
	}
	return msg.GetId(), atespace
}

func metadataTarget(ctx context.Context) (env, atespace string) {
	md, _ := metadata.FromIncomingContext(ctx)
	first := func(key string) string {
		if values := md.Get(key); len(values) > 0 {
			return values[0]
		}
		return ""
	}
	return first("x-env-id"), first("x-env-atespace")
}
