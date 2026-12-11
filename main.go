package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	cobra.CheckErr(newCommand().ExecuteContext(context.Background()))
}

func newCommand() *cobra.Command {
	return newCommandWithOpener(openBrowser)
}

func newCommandWithOpener(opener func(string) error) *cobra.Command {
	var addr string
	var noOpen bool
	cmd := &cobra.Command{
		Use:           "browsemd [directory]",
		Short:         "Browse and render a directory of Markdown files",
		Args:          cobra.MaximumNArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       version,
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			open := opener
			if noOpen {
				open = nil
			}
			return run(ctx, dir, addr, open)
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "127.0.0.1:0", "HTTP listen address (port 0 picks a free port)")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "Do not open the browser automatically")
	var output string
	var clean bool
	exportCmd := &cobra.Command{
		Use:   "export [directory]",
		Short: "Export a static HTML site",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			if output == "" {
				return errors.New("output directory must not be empty")
			}
			return runExport(dir, output, exportOptions{Clean: clean})
		},
	}
	exportCmd.Flags().StringVar(&output, "output", "", "output directory for the static HTML site")
	exportCmd.Flags().BoolVar(&clean, "clean", false, "remove the previous export from the output directory first")
	cobra.CheckErr(exportCmd.MarkFlagRequired("output"))
	cmd.AddCommand(exportCmd)
	return cmd
}

// shutdownTimeout bounds how long in-flight requests may delay shutdown.
var shutdownTimeout = 5 * time.Second

// run serves dir on addr until ctx is cancelled.
func run(ctx context.Context, dir, addr string, opener func(string) error) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}
	defer closeLogged(root, "root directory")
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	if opener != nil && ctx.Err() == nil {
		url := startURL(root, listenerURL(listener.Addr()))
		go func() {
			if err := opener(url); err != nil {
				log.Printf("Could not open browser: %v", err)
			}
		}()
	}
	return serve(ctx, root, listener)
}

// startURL returns the page to open first: the README.md in root if there is
// one, otherwise the base URL.
func startURL(root *os.Root, base string) string {
	const readme = "README.md"
	if info, err := root.Stat(readme); err == nil && info.Mode().IsRegular() {
		return base + "/" + readme
	}
	return base
}

func listenerURL(addr net.Addr) string {
	tcpAddr := addr.(*net.TCPAddr)
	host := tcpAddr.IP.String()
	if tcpAddr.IP.IsUnspecified() {
		if tcpAddr.IP.To4() != nil {
			host = "127.0.0.1"
		} else {
			host = "::1"
		}
	} else if tcpAddr.Zone != "" {
		host += "%" + tcpAddr.Zone
	}
	return (&url.URL{Scheme: "http", Host: net.JoinHostPort(host, fmt.Sprint(tcpAddr.Port))}).String()
}

func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "linux", "freebsd", "openbsd", "netbsd":
		cmd = exec.Command("xdg-open", url)
	default:
		return fmt.Errorf("automatic browser opening is not supported on %s", runtime.GOOS)
	}
	return cmd.Run()
}

func closeLogged(c io.Closer, name string) {
	if err := c.Close(); err != nil {
		log.Printf("close %s: %v", name, err)
	}
}

// serve serves root on listener until ctx is cancelled, then shuts down
// gracefully, forcing connections closed after shutdownTimeout.
func serve(ctx context.Context, root *os.Root, listener net.Listener) error {
	server := &http.Server{
		Handler:           newBrowser(root),
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	log.Printf("Browsing %s at %s", root.Name(), listenerURL(listener.Addr()))
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
			return fmt.Errorf("shutdown: %w", err)
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}
