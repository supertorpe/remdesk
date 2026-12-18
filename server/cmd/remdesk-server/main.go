package main

import (
	"flag"
	"fmt"
	"log"
	"os"

	"remdesk/server/internal/config"
	"remdesk/server/internal/session"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "start":
		fs := flag.NewFlagSet("start", flag.ContinueOnError)
		workdir := fs.String("workdir", config.Home(), "absolute remote workdir")
		resolution := fs.String("resolution", config.DefaultResolution, "WxH")
		keep := fs.Bool("keep", false, "keep session after disconnect")
		sep := len(args)
		for i, a := range args {
			if a == "--" {
				sep = i
				break
			}
		}
		if e := fs.Parse(args[:sep]); e != nil {
			os.Exit(2)
		}
		app := []string{}
		if sep < len(args) {
			app = args[sep+1:]
		}
		err = session.Start(config.StartConfig{
			Workdir: *workdir, Resolution: *resolution, Persist: *keep, App: app,
		})
	case "stop":
		// No ID: stop the sole live session (server decides; see
		// session.stopSoleLive). The launcher relies on this when
		// --session is absent.
		if len(args) == 0 {
			err = session.Stop("")
		} else {
			err = oneArg(cmd, args, session.Stop)
		}
	case "list":
		fs := flag.NewFlagSet("list", flag.ContinueOnError)
		full := fs.Bool("full", false, "print full session ids")
		machine := fs.Bool("machine", false, "legacy machine-readable lines")
		if e := fs.Parse(args); e != nil {
			os.Exit(2)
		}
		if fs.NArg() != 0 {
			err = fmt.Errorf("usage: remdesk-server list [--full|--machine]")
		} else {
			err = session.List(*full, *machine)
		}
	case "status":
		if len(args) == 0 {
			err = session.List(false, false)
		} else {
			err = session.Status(args[0])
		}
	case "exec":
		if len(args) < 3 || args[1] != "--" {
			err = fmt.Errorf("usage: remdesk-server exec ID -- APP ARG...")
		} else {
			err = session.Exec(args[0], args[2:])
		}
	case "logs":
		fs := flag.NewFlagSet("logs", flag.ContinueOnError)
		follow := fs.Bool("f", false, "follow log growth")
		if e := fs.Parse(args); e != nil {
			os.Exit(2)
		}
		if fs.NArg() != 1 {
			err = fmt.Errorf("usage: remdesk-server logs [-f] ID")
		} else {
			err = session.Logs(fs.Arg(0), *follow)
		}
	case "persist":
		err = oneArg(cmd, args, session.Persist)
	case "version":
		fmt.Printf("remdesk-server %s (%s, %s)\n", version, commit, date)
	case "__supervise":
		err = oneArg(cmd, args, session.Supervise)
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		// Output convention (F14): stdout carries machine-readable CLI
		// results (SESSION/LIST/STATUS lines) that the launcher parses;
		// stderr carries diagnostics. The __supervise process has both
		// streams redirected into the session log, which otherwise only
		// receives stdlib-log lines (vncproxy/webui) — so its failures go
		// through log too, keeping one style per destination.
		if cmd == "__supervise" {
			log.Print(err)
		} else {
			fmt.Fprintln(os.Stderr, "remdesk-server:", err)
		}
		os.Exit(1)
	}
}

func oneArg(cmd string, args []string, fn func(string) error) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: remdesk-server %s ID", cmd)
	}
	return fn(args[0])
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  remdesk-server start [--workdir DIR] [--resolution WxH] [--keep] [-- APP ARG...]
  remdesk-server stop [ID]
  remdesk-server list [--full|--machine]
  remdesk-server status [ID]
  remdesk-server exec ID -- APP ARG...
  remdesk-server logs [-f] ID
  remdesk-server persist ID
  remdesk-server version

note: session IDs may be given as unique prefixes (3+ chars).
      list and status are not read-only: they first prune stale
      sessions, killing their recorded process groups and deleting
      their metadata and sockets (session logs are kept for diagnosis).`)
}
