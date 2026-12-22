package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestBlackBoxSignalGracefulExit(t *testing.T) {
	bin := furlBinary(t)
	tmp := t.TempDir()
	remote := "file://" + filepath.Join(tmp, "remote")
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustFurl(t, bin, repoDir, nil, "init", remote)
	writeDemoFile(t, repoDir, "a.txt", "v1\n")
	mustFurl(t, bin, repoDir, nil, "commit", "base")
	mustFurl(t, bin, repoDir, nil, "push")

	for _, tc := range []struct {
		name     string
		sig      os.Signal
		wantCode int
	}{
		{"SIGINT", os.Interrupt, 130},
		{"SIGTERM", syscall.SIGTERM, 143},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(bin, "watch", "--interval", "200ms")
			cmd.Dir = repoDir
			var out, errOut bytes.Buffer
			cmd.Stdout = &out
			cmd.Stderr = &errOut
			if err := cmd.Start(); err != nil {
				t.Fatalf("start watch: %v", err)
			}
			time.Sleep(750 * time.Millisecond)
			if err := cmd.Process.Signal(tc.sig); err != nil {
				_ = cmd.Process.Kill()
				t.Fatalf("send %s: %v", tc.name, err)
			}
			waitCh := make(chan error, 1)
			go func() { waitCh <- cmd.Wait() }()
			select {
			case err := <-waitCh:
				if err == nil {
					t.Fatalf("interrupted watch should exit nonzero")
				}
				if code := cmd.ProcessState.ExitCode(); code != tc.wantCode {
					t.Fatalf("interrupted exit code = %d, want %d (stderr=%q)", code, tc.wantCode, errOut.String())
				}
			case <-time.After(10 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatalf("watch did not exit after %s", tc.name)
			}
			stderr := errOut.String()
			if !strings.Contains(stderr, "interrupted") || !strings.Contains(stderr, "Ctrl-C again") {
				t.Fatalf("interrupted stderr missing guidance: %q", stderr)
			}
			if strings.Contains(stderr, "context canceled") {
				t.Fatalf("interrupted output leaked raw context error: %q", stderr)
			}
		})
	}
}
