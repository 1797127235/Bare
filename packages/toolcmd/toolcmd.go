// Package toolcmd implements the hidden commands that projected tool stubs
// and the local search stub call. The bare CLI dispatches them before
// starting its frontend.
package toolcmd

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/1797127235/bare/packages/ipc"
	"github.com/1797127235/bare/packages/mount/vfs"
)

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	return fs
}

// Invoke runs the client side of a projected tool stub.
func Invoke(argv []string) error {
	fs := newFlagSet("__invoke")
	sock := fs.String("sock", "", "daemon unix socket path")
	tool := fs.String("tool", "", "projected tool name")
	if err := fs.Parse(argv); err != nil {
		return err
	}
	if *sock == "" || *tool == "" {
		return fmt.Errorf("__invoke: --sock and --tool are required")
	}
	rest := fs.Args()
	req := ipc.Request{Tool: *tool}
	if len(rest) > 0 && (rest[0] == "--help" || rest[0] == "-h") {
		req.Help = true
	} else {
		var stdin io.Reader
		if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice == 0 {
			stdin = os.Stdin
		}
		args, err := ipc.ParseArgs(rest, stdin)
		if err != nil {
			return err
		}
		req.Args = args
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	resp, err := ipc.Call(ctx, *sock, req)
	if err != nil {
		return err
	}
	if resp.OK {
		if resp.Text != "" {
			fmt.Println(resp.Text)
		}
		return nil
	}
	fmt.Fprintln(os.Stderr, resp.Error)
	os.Exit(resp.ExitCode)
	return nil
}

// Search answers the projected tools/search stub from a local manifest.
func Search(argv []string) error {
	fs := newFlagSet("__search")
	manifest := fs.String("manifest", "", "search stub script path containing embedded manifest")
	if err := fs.Parse(argv); err != nil {
		return err
	}
	if *manifest == "" {
		return fmt.Errorf("__search: --manifest is required")
	}
	script, err := os.ReadFile(*manifest)
	if err != nil {
		return err
	}
	entries, err := vfs.ParseSearchManifest(script)
	if err != nil {
		return err
	}
	matches, showHelp, err := vfs.RunSearch(entries, fs.Args())
	if err != nil {
		return err
	}
	if showHelp {
		fmt.Print(vfs.SearchUsage)
		return nil
	}
	for _, p := range matches {
		fmt.Println(p)
	}
	return nil
}
