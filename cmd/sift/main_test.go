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

	"github.com/grunclepug/sift/internal/store"
)

func TestStartupFailureExit(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()

	for _, tt := range []struct {
		name, addr string
		locked     bool
		want       string
	}{
		{"address taken", listener.Addr().String(), false, "address already in use"},
		{"library open elsewhere", "127.0.0.1:0", true, store.ErrInUse.Error()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			db := filepath.Join(dir, "sift.db")
			if tt.locked {
				lock, err := store.Lock(db)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = lock.Close() }()
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStartupFailureProcess$", "--",
				"--env", filepath.Join(dir, ".env"),
				"--db", db,
				"--media-dir", filepath.Join(dir, "media"),
				"--addr", tt.addr)
			cmd.Env = []string{"SIFT_TEST_STARTUP_FAILURE=1"}
			output, err := cmd.CombinedOutput()
			exitErr, ok := errors.AsType[*exec.ExitError](err)
			if !ok || exitErr.ExitCode() != 1 || !strings.Contains(string(output), tt.want) {
				t.Fatalf("expected exit status 1 with %q, got %v\n%s", tt.want, err, output)
			}
		})
	}
}

func TestStartupFailureProcess(t *testing.T) {
	if os.Getenv("SIFT_TEST_STARTUP_FAILURE") != "1" {
		t.Skip("run in subprocess")
	}
	args := flag.Args()
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	os.Args = append(os.Args[:1], args...)
	main()
}
