package main

import (
	"context"
	"errors"
	"flag"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestListenerFailureExit(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	occupiedAddr := listener.Addr().String()

	for _, tt := range []struct{ name, webAddr, spatialAddr string }{
		{"web", occupiedAddr, "off"},
		{"spatial", "127.0.0.1:0", occupiedAddr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestListenerFailureProcess$", "--",
				"--env", filepath.Join(dir, ".env"),
				"--db", filepath.Join(dir, "sift.db"),
				"--media-dir", filepath.Join(dir, "media"),
				"--addr", tt.webAddr, "--spatial-addr", tt.spatialAddr)
			cmd.Env = []string{"SIFT_TEST_LISTENER_FAILURE=1"}
			output, err := cmd.CombinedOutput()
			exitErr, ok := errors.AsType[*exec.ExitError](err)
			if !ok || exitErr.ExitCode() != 1 || !strings.Contains(string(output), tt.name+" server:") ||
				!strings.Contains(string(output), "address already in use") {
				t.Fatalf("expected %s listener failure with exit status 1, got %v\n%s", tt.name, err, output)
			}
		})
	}
}

func TestListenerFailureProcess(t *testing.T) {
	if os.Getenv("SIFT_TEST_LISTENER_FAILURE") != "1" {
		t.Skip("run in subprocess")
	}
	args := flag.Args()
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	os.Args = append(os.Args[:1], args...)
	main()
}
