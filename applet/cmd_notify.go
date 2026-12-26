package applet

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
)

func runNotifyCLI(args []string) int {
	fs := flag.NewFlagSet("notify", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		title   string
		body    string
		level   string
		event   string
		summary string
	)
	fs.StringVar(&title, "title", "", "Notification title")
	fs.StringVar(&body, "body", "", "Notification body")
	fs.StringVar(&level, "level", "info", "Severity level: info|warn|error")
	fs.StringVar(&event, "event", "", "Optional event tag")
	fs.StringVar(&summary, "summary", "", "Update host summary text instead of sending notification")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	client := newHostClientFromEnv()
	if strings.TrimSpace(summary) != "" {
		if err := client.Summary(context.Background(), summary); err != nil {
			fmt.Fprintf(os.Stderr, "notify: %v\n", err)
			return 1
		}
		return 0
	}
	if strings.TrimSpace(title) == "" {
		fmt.Fprintln(os.Stderr, "usage: notify --title <title> --body <body> [--level info|warn|error] [--event tag]")
		fmt.Fprintln(os.Stderr, "   or: notify --summary <text>")
		return 2
	}
	if err := client.Notify(context.Background(), title, body, level, event); err != nil {
		fmt.Fprintf(os.Stderr, "notify: %v\n", err)
		return 1
	}
	return 0
}
