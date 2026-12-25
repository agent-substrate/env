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

// Package mcp implements an MCP (Model Context Protocol) server using
// github.com/modelcontextprotocol/go-sdk/mcp, backed by FileSystemService
// and ProcessService gRPC clients.
package mcp

import (
	"context"
	"net/http"
	"sync"

	"github.com/agent-substrate/env/internal/ate"
	"github.com/agent-substrate/env/internal/requestlog"
	"github.com/agent-substrate/env/internal/tool"
	ateenvv1alpha "github.com/agent-substrate/env/proto/ateenv/v1alpha"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Server wraps an mcp.Server backed by a tool.Registry.
type Server struct {
	mcpServer *mcp.Server
}

// NewServer creates an MCP server using github.com/modelcontextprotocol/go-sdk.
func NewServer(reg *tool.Registry) *Server {
	mcpSrv := mcp.NewServer(&mcp.Implementation{
		Name:    "ate-env-api",
		Version: "1.0.0",
	}, nil)

	for _, t := range reg.Definitions() {
		mcpSrv.AddTool(t, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return reg.Invoke(ctx, req.Params.Name, req.Params.Arguments), nil
		})
	}

	return &Server{
		mcpServer: mcpSrv,
	}
}

// NewServerForClients creates an MCP server configured with tools backed by
// the provided FileSystemService and ProcessService gRPC clients.
func NewServerForClients(fsClient ateenvv1alpha.FileSystemServiceClient, procClient ateenvv1alpha.ProcessServiceClient) *Server {
	tools := NewTools(fsClient, procClient)
	reg := tool.NewRegistry()
	_ = reg.Register(tools...)
	return NewServer(reg)
}

// MCPServer returns the underlying mcp.Server instance.
func (s *Server) MCPServer() *mcp.Server {
	return s.mcpServer
}

// NewHandler returns an http.Handler that dynamically serves MCP requests for
// environment actors backed by client, recording each one with logger. A nil
// logger records nothing.
func NewHandler(client *ate.Client, logger *requestlog.Logger) http.Handler {
	var (
		mu      sync.Mutex
		servers = make(map[string]*Server)
	)

	getServer := func(atespace, id string) (*mcp.Server, error) {
		key := atespace + "/" + id
		mu.Lock()
		defer mu.Unlock()
		if s, ok := servers[key]; ok {
			return s.mcpServer, nil
		}
		conn, err := client.DialGuest(atespace, id)
		if err != nil {
			return nil, err
		}
		fsClient := ateenvv1alpha.NewFileSystemServiceClient(conn)
		procClient := ateenvv1alpha.NewProcessServiceClient(conn)
		srv := NewServerForClients(fsClient, procClient)
		srv.mcpServer.AddReceivingMiddleware(logCalls(logger, atespace, id))
		servers[key] = srv
		return srv.mcpServer, nil
	}

	return logRejections(logger, mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		id, atespace := target(r)
		if id == "" {
			return nil
		}
		s, err := getServer(atespace, id)
		if err != nil {
			return nil
		}
		return s
	}, &mcp.StreamableHTTPOptions{
		JSONResponse:               true,
		Stateless:                  true,
		DisableLocalhostProtection: true,
	}))
}
