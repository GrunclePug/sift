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

func TestListenerFailureExitStatus(t *testing.T) {
	for _, tc := range []struct {
		name, logPrefix string
	}{
		{"web", "web server:"},
		{"spatial", "spatial server:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()

			webAddr, spatialAddr := listener.Addr().String(), "off"
			if tc.name == "spatial" {
				webAddr, spatialAddr = "127.0.0.1:0", webAddr
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			dir := t.TempDir()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSiftExitStatusHelper$", "--",
				"-env", filepath.Join(dir, "absent.env"), "-addr", webAddr, "-spatial-addr", spatialAddr,
				"-db", filepath.Join(dir, "sift.db"), "-media-dir", filepath.Join(dir, "media"))
			cmd.Env = []string{"SIFT_TEST_EXIT_STATUS=1"}
			output, err := cmd.CombinedOutput()
			if ctx.Err() != nil {
				t.Fatalf("sift did not exit after the listener failure: %v\n%s", ctx.Err(), output)
			}
			if !strings.Contains(string(output), "server error") || !strings.Contains(string(output), tc.logPrefix) {
				t.Fatalf("expected a %s listener failure, got %v\n%s", tc.name, err, output)
			}
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				t.Fatalf("expected exit status 1 after the %s listener failure, got %v\n%s", tc.name, err, output)
			}
		})
	}
}

// Run the real CLI entry point in a child because it can call os.Exit.
func TestSiftExitStatusHelper(t *testing.T) {
	if os.Getenv("SIFT_TEST_EXIT_STATUS") != "1" {
		return
	}
	os.Args = append(os.Args[:1:1], flag.Args()...)
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	main()
}
