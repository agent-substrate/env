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

package requestlog_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/agent-substrate/env/internal/requestlog"
	ateenvv1alpha "github.com/agent-substrate/env/proto/ateenv/v1alpha"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const secret = "s3cret-canary"

// fakeAPI stands in for apiservice. Its errors quote the caller's input, as
// real ones can.
type fakeAPI struct {
	ateenvv1alpha.UnimplementedEnvironmentServiceServer
	ateenvv1alpha.UnimplementedProcessServiceServer
	ateenvv1alpha.UnimplementedFileSystemServiceServer
	release chan struct{}
}

func (f *fakeAPI) CreateEnvironment(context.Context, *ateenvv1alpha.CreateEnvironmentRequest) (*ateenvv1alpha.CreateEnvironmentResponse, error) {
	return &ateenvv1alpha.CreateEnvironmentResponse{}, nil
}

func (f *fakeAPI) StartProcess(_ context.Context, req *ateenvv1alpha.StartProcessRequest) (*ateenvv1alpha.Process, error) {
	return nil, status.Errorf(codes.NotFound, "cannot run %v", req.GetCommand())
}

// StreamProcessOutput sends one message, then holds the stream open until the
// test releases it or the client goes away.
func (f *fakeAPI) StreamProcessOutput(_ *ateenvv1alpha.StreamProcessOutputRequest, stream grpc.ServerStreamingServer[ateenvv1alpha.ProcessOutput]) error {
	if err := stream.Send(&ateenvv1alpha.ProcessOutput{Output: &ateenvv1alpha.ProcessOutput_Stdout{Stdout: []byte(secret)}}); err != nil {
		return err
	}
	select {
	case <-f.release:
		return nil
	case <-stream.Context().Done():
		return stream.Context().Err()
	}
}

func (f *fakeAPI) WriteFile(stream grpc.ClientStreamingServer[ateenvv1alpha.WriteFileRequest, ateenvv1alpha.WriteFileResponse]) error {
	for {
		if _, err := stream.Recv(); errors.Is(err, io.EOF) {
			return stream.SendAndClose(&ateenvv1alpha.WriteFileResponse{})
		} else if err != nil {
			return err
		}
	}
}

type fixture struct {
	api   *fakeAPI
	conn  *grpc.ClientConn
	lines chan string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	r, w := io.Pipe()
	f := &fixture{api: &fakeAPI{release: make(chan struct{})}, lines: make(chan string, 16)}
	go func() {
		for scan := bufio.NewScanner(r); scan.Scan(); {
			f.lines <- scan.Text()
		}
	}()
	t.Cleanup(func() { w.Close() })

	logger := requestlog.New(w)
	srv := grpc.NewServer(
		grpc.ChainUnaryInterceptor(logger.UnaryServerInterceptor()),
		grpc.ChainStreamInterceptor(logger.StreamServerInterceptor()),
	)
	ateenvv1alpha.RegisterEnvironmentServiceServer(srv, f.api)
	ateenvv1alpha.RegisterProcessServiceServer(srv, f.api)
	ateenvv1alpha.RegisterFileSystemServiceServer(srv, f.api)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	f.conn, err = grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.conn.Close() })
	return f
}

// expect reads the next line and checks its fields and that it leaks nothing.
func (f *fixture) expect(t *testing.T, want map[string]any) {
	t.Helper()
	select {
	case line := <-f.lines:
		if strings.Contains(line, secret) {
			t.Errorf("log leaks request data: %s", line)
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(line), &got); err != nil {
			t.Fatalf("not JSON: %q", line)
		}
		for key, value := range want {
			if got[key] != value {
				t.Errorf("%s = %v, want %v in %s", key, got[key], value, line)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no log line")
	}
}

func guestContext(t *testing.T) context.Context {
	return metadata.AppendToOutgoingContext(t.Context(),
		"x-env-id", "web-1", "x-env-atespace", "lab", "authorization", "Bearer "+secret)
}

func TestUnaryCalls(t *testing.T) {
	f := newFixture(t)

	// The atespace falls back to the template's, as the API itself does.
	if _, err := ateenvv1alpha.NewEnvironmentServiceClient(f.conn).CreateEnvironment(t.Context(), &ateenvv1alpha.CreateEnvironmentRequest{
		Id:       "web-1",
		Template: &ateenvv1alpha.Template{Atespace: "lab"},
	}); err != nil {
		t.Fatal(err)
	}
	f.expect(t, map[string]any{
		"msg": requestlog.Message, "protocol": "grpc", "atespace": "lab", "env": "web-1",
		"method": "EnvironmentService/CreateEnvironment", "outcome": "ok", "code": "OK",
	})

	_, err := ateenvv1alpha.NewProcessServiceClient(f.conn).StartProcess(guestContext(t), &ateenvv1alpha.StartProcessRequest{
		Command: []string{"echo", secret},
		Env:     map[string]string{"KEY": secret},
	})
	if status.Code(err) != codes.NotFound || !strings.Contains(err.Error(), secret) {
		t.Fatalf("logging changed the error: %v", err)
	}
	f.expect(t, map[string]any{
		"atespace": "lab", "env": "web-1", "method": "ProcessService/StartProcess",
		"outcome": "error", "code": "NotFound",
	})
}

func TestStreamingCalls(t *testing.T) {
	f := newFixture(t)
	proc := ateenvv1alpha.NewProcessServiceClient(f.conn)

	// The first message must arrive while the stream is still open, and the
	// line must wait for the end.
	stream, err := proc.StreamProcessOutput(guestContext(t), &ateenvv1alpha.StreamProcessOutputRequest{Follow: true})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := stream.Recv(); err != nil || string(out.GetStdout()) != secret {
		t.Fatalf("Recv = %v, %v", out, err)
	}
	select {
	case line := <-f.lines:
		t.Fatalf("logged before the stream ended: %s", line)
	default:
	}
	close(f.api.release)
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("Recv = %v, want EOF", err)
	}
	f.expect(t, map[string]any{"env": "web-1", "method": "ProcessService/StreamProcessOutput", "outcome": "ok"})

	upload, err := ateenvv1alpha.NewFileSystemServiceClient(f.conn).WriteFile(guestContext(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := upload.Send(&ateenvv1alpha.WriteFileRequest{Path: secret, Chunk: []byte(secret)}); err != nil {
		t.Fatal(err)
	}
	if _, err := upload.CloseAndRecv(); err != nil {
		t.Fatal(err)
	}
	f.expect(t, map[string]any{"env": "web-1", "method": "FileSystemService/WriteFile", "outcome": "ok"})
}

func TestCanceledStream(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(guestContext(t))
	defer cancel()
	stream, err := ateenvv1alpha.NewProcessServiceClient(f.conn).StreamProcessOutput(ctx, &ateenvv1alpha.StreamProcessOutputRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	cancel()
	f.expect(t, map[string]any{"outcome": "error", "code": "Canceled"})
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestRecord(t *testing.T) {
	// Neither may panic or report anything to the caller.
	(*requestlog.Logger)(nil).Record(requestlog.Entry{})
	requestlog.New(brokenWriter{}).Record(requestlog.Entry{})

	var out strings.Builder
	requestlog.New(&out).Record(requestlog.Entry{
		Env:      strings.Repeat("é", 5000),
		Tool:     "a\nb",
		Code:     requestlog.CodeOK,
		Duration: 1500 * time.Microsecond,
	})
	if strings.Count(out.String(), "\n") != 1 {
		t.Errorf("caller input split the line: %q", out.String())
	}
	var got struct {
		Env, Atespace string
		Duration      float64 `json:"duration_ms"`
	}
	if err := json.Unmarshal([]byte(out.String()), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Env) > 128 || got.Atespace != "ate-env" || got.Duration != 1.5 {
		t.Errorf("got %d-byte env, atespace %q, %v ms", len(got.Env), got.Atespace, got.Duration)
	}
}
