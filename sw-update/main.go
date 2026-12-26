package main

//go:generate go-winres make

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const usage = `sw-update — software update checker

Commands:
  check [-v] [name]  Check for updates (all enabled apps, or a specific app)
                     -v / --verbose: also show up-to-date apps
  list               List all configured apps and their known versions
  install <name>     Download latest release and run/open installer
                     (runs the app's custom update command if configured)
  update <name>      Alias for install — run the app's update command/installer
  add                Add a new app interactively
  remove <name>      Remove an app from the config
  enable <name>      Enable an app for checking
  disable <name>     Disable an app without removing it
  mark <name>        Mark current latest as seen/installed (skip next update prompt)
  import <file>      Bootstrap config from a Netscape bookmarks HTML file
  clean              Remove state entries for apps no longer in the config

Environment:
  GITHUB_PERSONAL_ACCESS_TOKEN       GitHub personal access token
                     Without it: 60 API requests/hour (shared by IP)
                     With it:  5000 requests/hour
`

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(1)
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	// Only check and install/update catch Ctrl+C: the others finish at once
	// or, like add, read stdin with no way to stop, and save nothing until the
	// end.
	case "check":
		err = cmdCheck(interruptContext(), args)
	case "list":
		err = cmdList(args)
	case "install", "update":
		err = cmdInstall(interruptContext(), args)
	case "add":
		err = cmdAdd(args)
	case "remove":
		err = cmdRemove(args)
	case "enable":
		err = cmdEnable(args)
	case "disable":
		err = cmdDisable(args)
	case "mark":
		err = cmdMark(args)
	case "import":
		err = cmdImport(args)
	case "clean":
		err = cmdClean(args)
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n%s", cmd, usage)
		os.Exit(1)
	}

	os.Exit(exitCode(os.Stderr, err))
}

// atMostArgs returns an error if args has more than the n a command takes,
// which would otherwise be ignored. It blames an unknown option before a name.
func atMostArgs(args []string, n int) error {
	if len(args) <= n {
		return nil
	}
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			return fmt.Errorf("unknown option %q", a)
		}
	}
	if n == 0 {
		return fmt.Errorf("unexpected argument %q: this command takes none", args[0])
	}
	return fmt.Errorf("unexpected argument %q: quote a name or path that has spaces", args[n])
}

// exitCode reports err on w and returns the exit code for it: 130 for an
// interrupt.
func exitCode(w io.Writer, err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, context.Canceled):
		fmt.Fprintln(w, "\nInterrupted.")
		return 130
	default:
		fmt.Fprintf(w, "Error: %v\n", err)
		return 1
	}
}
