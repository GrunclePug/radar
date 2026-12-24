// Command radar watches for news about coding agents and posts it to Discord.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	_ "time/tzdata" // deadlines are set in Pacific Time, wherever this runs

	"github.com/grunclepug/radar/internal/config"
	"github.com/grunclepug/radar/internal/discord"
	"github.com/grunclepug/radar/internal/radar"
	"github.com/grunclepug/radar/internal/store"
	"github.com/grunclepug/rig/flock"
)

// Version is set by make build.
var Version = "dev"

const usage = `radar watches for news about coding agents and posts it to Discord.

Usage: radar <command> [flags]

Commands:
  run            check the sources every five minutes and post urgent news
                   --once     one cycle, then exit
                   --dry-run  print posts instead, on a copy of the database
  digest data    print what the next digest could cover, as JSON
                   --weekly   the longer one, as on Sundays
  digest post    post the digest text given on standard input
                   --id       which digest, from digest data
                   --dry-run  check and print it instead
  digest skip    record that there is nothing worth posting
                   --id       which digest, from digest data
                   --reason   why
  status         show sources, recent pings and the last digest
  preview        replay recent news and print the pings it would have caused
                   --days     how far back (default 30)
  test           post a test message
                   --channel  urgent or digest (default urgent)
                   --mention  mention you, as a real ping does
                   --loud     notify the channel; without it the post is silent
  version        print the version

Every command takes --env-file (default ~/.config/radar/.env).
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := dispatch(ctx, os.Args[1:])
	switch {
	case errors.Is(err, flag.ErrHelp):
	case err != nil:
		fmt.Fprintln(os.Stderr, "radar:", err)
		stop()
		os.Exit(1)
	}
}

func dispatch(ctx context.Context, args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("no command given")
	}
	cmd, args := args[0], args[1:]
	switch cmd {
	case "run":
		return run(ctx, args)
	case "digest":
		return digest(ctx, args)
	case "status":
		return status(ctx, args)
	case "preview":
		return preview(ctx, args)
	case "test":
		return test(ctx, args)
	case "version", "--version", "-v":
		fmt.Println("radar", Version)
		return nil
	case "help", "--help", "-h":
		fmt.Print(usage)
		return nil
	}
	return fmt.Errorf("unknown command %q; see radar --help", cmd)
}

// flags returns a flag set with the options every command has.
func flags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet("radar "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	path, err := config.EnvFile()
	if err != nil {
		path = ".env"
	}
	return fs, fs.String("env-file", path, "")
}

func parse(fs *flag.FlagSet, args []string) error {
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Print(usage)
		return err
	}
	if err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%s takes no argument %q", fs.Name(), fs.Arg(0))
	}
	return nil
}

// app is an open radar.
type app struct {
	*radar.Radar
	cfg    config.Config
	store  *store.Store
	urgent radar.Poster
	digest radar.Poster
	host   string
	close  func()
}

// open loads the settings and the database. A dry app works on a copy of the
// database and prints what it would post.
func open(ctx context.Context, envFile string, dry bool) (*app, error) {
	cfg, err := config.Load(envFile)
	if err != nil {
		return nil, err
	}
	a := &app{cfg: cfg}
	if a.host, err = os.Hostname(); err != nil {
		return nil, err
	}
	if !dry {
		a.urgent, a.digest = discord.New(cfg.UrgentWebhook, Version), discord.New(cfg.DigestWebhook, Version)
		if a.store, err = store.Open(ctx, cfg.DB); err != nil {
			return nil, err
		}
		a.close = func() { a.store.Close() }
	} else {
		a.urgent, a.digest = printer("#urgent"), printer("#digest")
		if a.store, a.close, err = openCopy(ctx, cfg.DB); err != nil {
			return nil, err
		}
	}
	a.Radar = radar.New(cfg, a.store, Version, a.host, a.urgent, a.digest)
	return a, nil
}

// openCopy opens a throwaway copy of the database at path, or an empty one if
// there is none.
func openCopy(ctx context.Context, path string) (*store.Store, func(), error) {
	dir, err := os.MkdirTemp("", "radar-")
	if err != nil {
		return nil, nil, err
	}
	remove := func() { os.RemoveAll(dir) }
	copied := filepath.Join(dir, "radar.db")
	if path != "" {
		if _, err := os.Stat(path); err == nil {
			if err := store.Copy(ctx, path, copied); err != nil {
				remove()
				return nil, nil, err
			}
		}
	}
	st, err := store.Open(ctx, copied)
	if err != nil {
		remove()
		return nil, nil, err
	}
	return st, func() { st.Close(); remove() }, nil
}

// printer prints posts instead of sending them.
type printer string

func (p printer) Post(_ context.Context, m discord.Message) (string, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return "", err
	}
	fmt.Printf("would post to %s:\n", string(p))
	return "dry-run", printJSON(v)
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func run(ctx context.Context, args []string) error {
	fs, env := flags("run")
	once := fs.Bool("once", false, "")
	dry := fs.Bool("dry-run", false, "")
	if err := parse(fs, args); err != nil {
		return err
	}
	a, err := open(ctx, *env, *dry)
	if err != nil {
		return err
	}
	defer a.close()
	if !*dry {
		if err := a.cfg.CheckWebhooks(); err != nil {
			return err
		}
		// Two of them would post everything twice.
		lock, err := flock.Acquire(a.cfg.DB + ".lock")
		if errors.Is(err, flock.ErrBusy) {
			return errors.New("already running")
		}
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	slog.Info("radar started", "version", Version, "dry_run", *dry)
	if *once {
		return a.Cycle(ctx)
	}
	return a.Run(ctx)
}

func digest(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("digest needs data, post or skip")
	}
	cmd, args := args[0], args[1:]
	fs, env := flags("digest " + cmd)
	var weekly, dry bool
	var reason string
	var id int64
	if cmd == "post" || cmd == "skip" {
		fs.Int64Var(&id, "id", 0, "")
	}
	switch cmd {
	case "data":
		fs.BoolVar(&weekly, "weekly", false, "")
	case "post":
		fs.BoolVar(&dry, "dry-run", false, "")
	case "skip":
		fs.StringVar(&reason, "reason", "", "")
	default:
		return fmt.Errorf("digest has no command %q; it has data, post and skip", cmd)
	}
	if err := parse(fs, args); err != nil {
		return err
	}
	a, err := open(ctx, *env, dry)
	if err != nil {
		return err
	}
	defer a.close()
	switch cmd {
	case "data":
		data, err := a.DigestData(ctx, weekly)
		if err != nil {
			return err
		}
		return printJSON(data)
	case "post":
		if !dry {
			if err := a.cfg.CheckWebhooks(); err != nil {
				return err
			}
		}
		text, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
		if err != nil {
			return err
		}
		if err := a.PostDigest(ctx, id, string(text)); err != nil {
			return err
		}
		if !dry {
			fmt.Println("posted")
		}
		return nil
	default:
		if err := a.SkipDigest(ctx, id, reason); err != nil {
			return err
		}
		fmt.Println("skipped")
		return nil
	}
}

func status(ctx context.Context, args []string) error {
	fs, env := flags("status")
	if err := parse(fs, args); err != nil {
		return err
	}
	a, err := open(ctx, *env, true)
	if err != nil {
		return err
	}
	defer a.close()
	return a.Status(ctx, os.Stdout)
}

func preview(ctx context.Context, args []string) error {
	fs, env := flags("preview")
	days := fs.Int("days", 30, "")
	if err := parse(fs, args); err != nil {
		return err
	}
	cfg, err := config.Load(*env)
	if err != nil {
		return err
	}
	st, remove, err := openCopy(ctx, "")
	if err != nil {
		return err
	}
	defer remove()
	return radar.New(cfg, st, Version, "", printer(""), printer("")).Preview(ctx, os.Stdout, *days)
}

func test(ctx context.Context, args []string) error {
	fs, env := flags("test")
	channel := fs.String("channel", "urgent", "")
	mention := fs.Bool("mention", false, "")
	loud := fs.Bool("loud", false, "")
	if err := parse(fs, args); err != nil {
		return err
	}
	cfg, err := config.Load(*env)
	if err != nil {
		return err
	}
	if err := cfg.CheckWebhooks(); err != nil {
		return err
	}
	host, err := os.Hostname()
	if err != nil {
		return err
	}
	webhook, user := cfg.UrgentWebhook, ""
	switch *channel {
	case "urgent":
		if *mention {
			user = cfg.MentionID
		}
	case "digest":
		webhook = cfg.DigestWebhook
		if *mention {
			return errors.New("the digest channel never mentions anyone")
		}
	default:
		return fmt.Errorf("no channel %q", *channel)
	}
	if _, err := discord.New(webhook, Version).Post(ctx, radar.TestMessage(host, user, !*loud)); err != nil {
		return err
	}
	fmt.Println("posted")
	return nil
}
