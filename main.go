// scopy shares one folder of this computer through a link: the person who
// gets the link can browse and download that folder (and, with --write,
// change it), and nothing else.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var version = "dev"

const usage = `scopy shares one folder of this computer through a link.

Usage:
  scopy [folder] [flags]

With no folder, scopy asks which one to share.

Flags:
  -w, --write        let them upload, rename and delete (default: read-only)
      --lan          no tunnel: share on this network only, over plain http
      --port N       local port to listen on (default: any free port)
      --expire DUR   stop sharing after DUR, like 30m or 2h
      --version      print the version and exit
`

type options struct {
	folder  string
	write   bool
	lan     bool
	port    int
	expire  time.Duration
	version bool
}

// usageError means the flag package has already told the user what's wrong.
type usageError struct{ error }

func main() {
	err := run(os.Args[1:])
	var ue usageError
	switch {
	case err == nil || errors.Is(err, flag.ErrHelp):
	case errors.As(err, &ue):
		os.Exit(2)
	default:
		fmt.Fprintln(os.Stderr, "scopy:", err)
		os.Exit(1)
	}
}

func parseArgs(args []string) (options, error) {
	var o options
	fl := flag.NewFlagSet("scopy", flag.ContinueOnError)
	fl.Usage = func() { fmt.Fprint(fl.Output(), usage) }
	fl.BoolVar(&o.write, "write", false, "")
	fl.BoolVar(&o.write, "w", false, "")
	fl.BoolVar(&o.lan, "lan", false, "")
	fl.IntVar(&o.port, "port", 0, "")
	fl.DurationVar(&o.expire, "expire", 0, "")
	fl.BoolVar(&o.version, "version", false, "")

	// The flag package stops at the first non-flag, so parse again after
	// each one: "scopy ~/Shared --write" should work.
	var pos []string
	for {
		if err := fl.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return o, err
			}
			return o, usageError{err}
		}
		args = fl.Args()
		if len(args) == 0 {
			break
		}
		pos, args = append(pos, args[0]), args[1:]
	}
	if len(pos) > 1 {
		return o, fmt.Errorf("give one folder, not %d (put quotes around a path with spaces)", len(pos))
	}
	if len(pos) == 1 {
		o.folder = pos[0]
	}
	if o.port < 0 || o.port > 65535 {
		return o, fmt.Errorf("--port must be between 0 and 65535")
	}
	if o.expire < 0 {
		return o, fmt.Errorf("--expire must be positive")
	}
	return o, nil
}

func run(args []string) error {
	o, err := parseArgs(args)
	if err != nil {
		return err
	}
	if o.version {
		fmt.Println("scopy", version)
		return nil
	}

	var abs string
	if o.folder == "" {
		if !isTerminal(os.Stdin) {
			return errors.New("no folder given. Run: scopy <folder> [--write]")
		}
		if abs, err = askFolder(&o, bufio.NewReader(os.Stdin), os.Stdout); err != nil {
			return err
		}
	} else if abs, err = resolveFolder(o.folder); err != nil {
		return err
	}

	root, err := os.OpenRoot(abs)
	if err != nil {
		return err
	}
	defer root.Close()

	host := "127.0.0.1" // behind the tunnel nothing needs to reach us directly
	if o.lan {
		host = ""
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(o.port)))
	if err != nil {
		return err
	}
	port := ln.Addr().(*net.TCPAddr).Port

	token := newToken()
	logf := func(format string, a ...any) {
		fmt.Printf("  %s  %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, a...))
	}
	s := newServer(root, displayName(abs), token, o.write, !o.lan, logf)
	hs := &http.Server{Handler: s, ReadHeaderTimeout: 30 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- hs.Serve(ln) }()
	defer s.removeUnfinished() // runs after hs.Close
	defer hs.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if o.expire > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.expire)
		defer cancel()
	}

	access := "read-only (they can browse and download)"
	if o.write {
		access = "read and write (they can also upload, rename and delete)"
	}
	fmt.Printf("\nscopy %s\n  Folder: %s\n  Access: %s\n", version, abs, access)

	var links []string
	var tunnelDone <-chan struct{}
	if o.lan {
		for _, ip := range lanIPs() {
			links = append(links, fmt.Sprintf("http://%s/?key=%s", net.JoinHostPort(ip, strconv.Itoa(port)), token))
		}
		if len(links) == 0 {
			links = append(links, fmt.Sprintf("http://localhost:%d/?key=%s", port, token))
		}
	} else {
		fmt.Println("  Starting the tunnel...")
		t, err := startTunnel(ctx, fmt.Sprintf("http://127.0.0.1:%d", port), func(msg string) { fmt.Println("  " + msg) })
		if err != nil {
			if ctx.Err() != nil {
				fmt.Println("\nStopped.")
				return nil
			}
			return fmt.Errorf("%w\n  To share on this network only, without a tunnel, add --lan", err)
		}
		defer t.Stop()
		tunnelDone = t.Done()
		links = append(links, t.URL+"/?key="+token)
	}

	fmt.Println()
	if len(links) == 1 {
		fmt.Printf("  Link:  %s\n", links[0])
	} else {
		fmt.Println("  Links (use the one on the same network as them):")
		for _, l := range links {
			fmt.Printf("    %s\n", l)
		}
	}
	fmt.Println()
	if o.lan {
		fmt.Println("  Anyone who can reach this computer at one of these addresses, and has the link, can open it.")
	} else {
		fmt.Println("  Send this link. Anyone who has it can get in, so share it only with them.")
	}
	if o.expire > 0 {
		fmt.Printf("  Sharing stops at %s.\n", time.Now().Add(o.expire).Format("15:04"))
	}
	fmt.Print("  Press Ctrl+C to stop sharing.\n\n")

	select {
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			fmt.Println("\nTime's up.")
		}
	case <-tunnelDone:
		err = errors.New("the tunnel closed unexpectedly; run scopy again for a new link")
	case err = <-serveErr:
	}
	fmt.Println("Stopped sharing.")
	return err
}

// askFolder asks on the terminal which folder to share and whether to allow
// changes. Sharing a whole home folder or drive takes an extra yes.
func askFolder(o *options, in *bufio.Reader, out io.Writer) (string, error) {
	cwd, _ := os.Getwd()
	fmt.Fprintln(out, "scopy shares one folder through a link.")
	for {
		fmt.Fprintf(out, "Folder to share [%s]: ", cwd)
		line, err := readLine(in)
		if err != nil {
			return "", err
		}
		if line == "" {
			line = cwd
		}
		abs, err := resolveFolder(line)
		if err != nil {
			fmt.Fprintln(out, " ", err)
			continue
		}
		if what := broadFolder(abs); what != "" {
			fmt.Fprintf(out, "That's %s. Share everything in it? [y/N]: ", what)
			if ok, err := readYes(in); err != nil {
				return "", err
			} else if !ok {
				continue
			}
		}
		if !o.write {
			fmt.Fprint(out, "Let them upload, rename and delete files too? [y/N]: ")
			if o.write, err = readYes(in); err != nil {
				return "", err
			}
		}
		return abs, nil
	}
}

func readLine(in *bufio.Reader) (string, error) {
	line, err := in.ReadString('\n')
	if err != nil && (line == "" || !errors.Is(err, io.EOF)) {
		return "", errors.New("no answer; stopped")
	}
	line = strings.TrimSpace(line)
	// Windows "Copy as path" and dragging a folder into a terminal add quotes.
	if len(line) >= 2 && (line[0] == '"' || line[0] == '\'') && line[len(line)-1] == line[0] {
		line = line[1 : len(line)-1]
	}
	return line, nil
}

func readYes(in *bufio.Reader) (bool, error) {
	a, err := readLine(in)
	if err != nil {
		return false, err
	}
	a = strings.ToLower(a)
	return a == "y" || a == "yes", nil
}

func resolveFolder(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[1:])
		}
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("there's no folder at %s", abs)
		}
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%s is a file; give the folder it's in", abs)
	}
	return abs, nil
}

// broadFolder describes abs if it is too big to share without asking twice.
func broadFolder(abs string) string {
	if filepath.Dir(abs) == abs {
		return "a whole drive"
	}
	if home, err := os.UserHomeDir(); err == nil {
		if same(abs, home) {
			return "your whole home folder"
		}
		if same(abs, filepath.Dir(home)) {
			return "every user's home folder"
		}
	}
	return ""
}

func same(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

func displayName(abs string) string {
	b := filepath.Base(abs)
	if b == "." || b == string(filepath.Separator) || strings.HasSuffix(b, ":") || b == "" {
		return abs
	}
	return b
}

func newToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func lanIPs() []string {
	var ips []string
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			if ip4 := ipn.IP.To4(); ip4 != nil && !ip4.IsLinkLocalUnicast() {
				ips = append(ips, ip4.String())
			}
		}
	}
	return ips
}
