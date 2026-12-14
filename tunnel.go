package main

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// A quick tunnel URL looks like https://word-word-word.trycloudflare.com.
// Requiring a hyphen skips api.trycloudflare.com in cloudflared's errors.
var reTunnelURL = regexp.MustCompile(`https://[a-z0-9]+(?:-[a-z0-9]+)+\.trycloudflare\.com`)

// tunnel is a running cloudflared quick tunnel.
type tunnel struct {
	URL  string
	cmd  *exec.Cmd
	done chan struct{} // closed when cloudflared exits
}

func (t *tunnel) Done() <-chan struct{} { return t.done }

// Stop kills cloudflared and waits for it to exit. Killing is fine: the
// public hostname goes away as soon as its connections drop.
func (t *tunnel) Stop() {
	if t.cmd.Process != nil {
		t.cmd.Process.Kill()
	}
	select {
	case <-t.done:
	case <-time.After(5 * time.Second):
	}
}

// startTunnel runs a Cloudflare quick tunnel to local and returns once the
// public URL answers (or after a short wait if it doesn't yet).
func startTunnel(ctx context.Context, local string, say func(string)) (*tunnel, error) {
	dir, err := cacheDir()
	if err != nil {
		return nil, err
	}
	bin, err := findCloudflared(ctx, dir, say)
	if err != nil {
		return nil, err
	}
	// An existing ~/.cloudflared/config.yml that names a tunnel makes
	// cloudflared refuse a quick tunnel, so give it a config of our own.
	// (It complains about an empty one, hence the setting.)
	cfg := filepath.Join(dir, "cloudflared.yml")
	if err := os.WriteFile(cfg, []byte("# Written by scopy so cloudflared ignores ~/.cloudflared/config.yml.\nno-autoupdate: true\n"), 0o644); err != nil {
		return nil, err
	}

	// Cloudflare sometimes refuses new quick tunnels for a moment (HTTP 429).
	for attempt := 1; ; attempt++ {
		t, busy, err := runQuickTunnel(ctx, bin, cfg, local)
		if err == nil || !busy || attempt == 4 {
			if err == nil && !probe(ctx, t.URL+"/healthz", 20*time.Second) && ctx.Err() == nil {
				say("(The link can take a few more seconds to start working.)")
			}
			return t, err
		}
		wait := time.Duration(attempt*5) * time.Second
		say(fmt.Sprintf("Cloudflare is busy; trying again in %d seconds...", int(wait.Seconds())))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
}

// runQuickTunnel starts cloudflared and waits until it has both a public
// URL and a connection to Cloudflare. busy reports a refusal worth retrying.
func runQuickTunnel(ctx context.Context, bin, cfg, local string) (t *tunnel, busy bool, err error) {
	cmd := exec.Command(bin, "tunnel", "--config", cfg, "--url", local)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, false, err
	}
	prepareChild(cmd)
	if err := cmd.Start(); err != nil {
		return nil, false, fmt.Errorf("starting cloudflared: %w", err)
	}
	afterStart(cmd)

	t = &tunnel{cmd: cmd, done: make(chan struct{})}
	urlCh := make(chan string, 1)
	readyCh := make(chan struct{}, 1)
	var mu sync.Mutex
	var tail []string // cloudflared's last lines, to explain a failure
	go func() {
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		gotURL, gotReady := false, false
		for sc.Scan() {
			line := sc.Text()
			if !strings.Contains(line, "Thank you for trying") {
				mu.Lock()
				if tail = append(tail, line); len(tail) > 12 {
					tail = tail[1:]
				}
				mu.Unlock()
			}
			if !gotURL {
				if u := reTunnelURL.FindString(line); u != "" {
					urlCh <- u
					gotURL = true
				}
			}
			if !gotReady && strings.Contains(line, "Registered tunnel connection") {
				readyCh <- struct{}{}
				gotReady = true
			}
		}
		io.Copy(io.Discard, stderr)
		cmd.Wait()
		close(t.done)
	}()

	fail := func(msg string) (*tunnel, bool, error) {
		t.Stop()
		mu.Lock()
		last := strings.Join(tail, "\n    ")
		mu.Unlock()
		busy := strings.Contains(last, "status 429") || strings.Contains(last, "Too Many Requests")
		if busy {
			msg = "Cloudflare isn't handing out new quick tunnels right now (too many requests); try again in a minute"
		}
		if last != "" {
			msg += "\n  cloudflared said:\n    " + last
		}
		return nil, busy, errors.New(msg)
	}

	timeout := time.NewTimer(60 * time.Second)
	defer timeout.Stop()
	// Wait for both the URL and the first connection, in either order.
	for range 2 {
		select {
		case u := <-urlCh:
			t.URL = u
		case <-readyCh:
		case <-t.done:
			return fail("the tunnel didn't start")
		case <-timeout.C:
			return fail("the tunnel didn't start within a minute (is this computer online?)")
		case <-ctx.Done():
			t.Stop()
			return nil, false, ctx.Err()
		}
	}
	return t, false, nil
}

// probe waits until url answers 200, for at most within. It looks the
// name up at 1.1.1.1 directly: asking this computer's resolver before
// Cloudflare has published the name would get "not found" cached, and the
// link would then fail on this computer for minutes.
func probe(ctx context.Context, url string, within time.Duration) bool {
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, "1.1.1.1:53")
		},
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{Timeout: 5 * time.Second, Resolver: resolver}).DialContext
	tr.DisableKeepAlives = true
	client := &http.Client{Timeout: 5 * time.Second, Transport: tr}
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return false
		}
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
	return false
}

func cacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "scopy")
	return dir, os.MkdirAll(dir, 0o755)
}

// findCloudflared returns a cloudflared to run: the one on PATH, else one
// scopy downloaded before (refreshed after 60 days, since Cloudflare stops
// supporting old versions), else a fresh download.
func findCloudflared(ctx context.Context, dir string, say func(string)) (string, error) {
	if p, err := exec.LookPath("cloudflared"); err == nil {
		return p, nil
	}
	name := "cloudflared"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	p := filepath.Join(dir, name)
	if fi, err := os.Stat(p); err == nil {
		if time.Since(fi.ModTime()) > 60*24*time.Hour {
			say("Updating cloudflared...")
			if err := downloadCloudflared(ctx, p); err != nil {
				say("(Couldn't update it; using the old one.)")
			}
		}
		return p, nil
	}
	say("Downloading cloudflared, Cloudflare's tunnel program (once, about 40 MB)...")
	if err := downloadCloudflared(ctx, p); err != nil {
		return "", fmt.Errorf("downloading cloudflared: %w", err)
	}
	return p, nil
}

func cloudflaredAsset() (string, error) {
	goos, arch := runtime.GOOS, runtime.GOARCH
	switch goos {
	case "linux":
		switch arch {
		case "amd64", "arm64", "arm", "386":
			return "cloudflared-linux-" + arch, nil
		}
	case "windows":
		switch arch {
		case "amd64", "arm64": // no arm64 build; Windows on ARM runs the x64 one
			return "cloudflared-windows-amd64.exe", nil
		case "386":
			return "cloudflared-windows-386.exe", nil
		}
	case "darwin":
		switch arch {
		case "amd64", "arm64":
			return "cloudflared-darwin-" + arch + ".tgz", nil
		}
	}
	return "", fmt.Errorf("there's no cloudflared download for %s/%s; install cloudflared yourself, or use --lan", goos, arch)
}

func downloadCloudflared(ctx context.Context, dest string) error {
	asset, err := cloudflaredAsset()
	if err != nil {
		return err
	}
	url := "https://github.com/cloudflare/cloudflared/releases/latest/download/" + asset
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}

	var src io.Reader = resp.Body
	if strings.HasSuffix(asset, ".tgz") {
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			return err
		}
		tr := tar.NewReader(gz)
		for {
			h, err := tr.Next()
			if err != nil {
				return fmt.Errorf("no cloudflared in %s: %w", asset, err)
			}
			if h.Typeflag == tar.TypeReg && path.Base(h.Name) == "cloudflared" {
				src = tr
				break
			}
		}
	}

	tmp, err := os.CreateTemp(filepath.Dir(dest), "cloudflared-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, src)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if src == resp.Body && resp.ContentLength > 0 && n != resp.ContentLength {
		return fmt.Errorf("download cut short (%d of %d bytes)", n, resp.ContentLength)
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dest)
}
