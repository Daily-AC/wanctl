package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"golang.org/x/term"

	"wanctl/internal/config"
)

const (
	hostedRelay  = "https://wanctl-relay.z10.dev"
	hostedPortal = "https://wanctl.z10.dev"
	selfHostDocs = "https://wc.z10.dev/docs/self-hosting/"
)

type firstRunAction int

const (
	firstRunProceed firstRunAction = iota
	firstRunAsk
	firstRunExplain
)

type firstRunInput struct {
	Relay       string
	Interactive bool
	NoPrompt    bool
	Android     bool
}

func decideFirstRun(in firstRunInput) firstRunAction {
	if in.Relay != "" {
		return firstRunProceed
	}
	if in.Android || in.NoPrompt || !in.Interactive {
		return firstRunExplain
	}
	return firstRunAsk
}

var stdioIsTerminal = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

func promptSuppressed() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("WANCTL_NO_PROMPT"))) {
	case "", "0", "false", "no":
		return false
	}
	return true
}

func firstRunInputNow(flagRelay string) firstRunInput {
	relay := strings.TrimSpace(flagRelay)
	if relay == "" {
		relay, _ = config.Setting("relay")
	}
	return firstRunInput{
		Relay:       relay,
		Interactive: stdioIsTerminal(),
		NoPrompt:    promptSuppressed(),
		Android:     runtime.GOOS == "android",
	}
}

// ensureRelayConfigured prompts once on an interactive TTY or fails with setup
// instructions when no relay is configured.
func ensureRelayConfigured(flagRelay string) error {
	in := firstRunInputNow(flagRelay)
	switch decideFirstRun(in) {
	case firstRunAsk:
		return askInstance(bufio.NewReader(os.Stdin), os.Stdout)
	case firstRunExplain:
		if in.Android {
			_, err := config.Relay()
			return err
		}
		return errNoInstanceConfigured()
	}
	return nil
}

func errNoInstanceConfigured() error {
	return fmt.Errorf(`no relay configured, so wanctl does not know which instance to talk to.
Use the project's hosted instance (invite-only — sign in with GitHub at %s and ask for access):
  wanctl config set relay=%s portal=%s
Or a relay you run yourself (%s):
  wanctl config set relay=https://your-relay portal=https://your-portal`,
		hostedPortal, hostedRelay, hostedPortal, selfHostDocs)
}

func askInstance(in *bufio.Reader, out io.Writer) error {
	fmt.Fprintf(out, `wanctl is not pointed at an instance yet. Which relay should it use?

  1) The project's hosted instance — %s
     Invite-only: sign in with GitHub there and ask for access.
  2) A relay you run yourself — %s

`, hostedPortal, selfHostDocs)
	for tries := 0; tries < 3; tries++ {
		fmt.Fprint(out, "Choice [1/2]: ")
		line, err := in.ReadString('\n')
		if err != nil {
			return fmt.Errorf("read choice: %w", err)
		}
		switch strings.TrimSpace(line) {
		case "1":
			if err := configSet([]string{"relay=" + hostedRelay, "portal=" + hostedPortal}); err != nil {
				return err
			}
			fmt.Fprintf(out, "The hosted instance is invite-only: sign in at %s and ask for access.\n", hostedPortal)
			return nil
		case "2":
			return askOwnInstance(in, out)
		case "":
			return fmt.Errorf("cancelled; configure it later with `wanctl config set relay=... portal=...`")
		default:
			fmt.Fprintln(out, "Answer 1 or 2.")
		}
	}
	return fmt.Errorf("no choice after three tries; configure it with `wanctl config set relay=... portal=...`")
}

func askOwnInstance(in *bufio.Reader, out io.Writer) error {
	var pending []string
	if _, err := config.Relay(); err != nil {
		v, err := promptSetting(in, out, "relay", "Relay URL (e.g. https://relay.example.com): ")
		if err != nil {
			return err
		}
		pending = append(pending, "relay="+v)
	}
	if _, err := config.Portal(); err != nil {
		v, err := promptSetting(in, out, "portal", "Portal URL (e.g. https://portal.example.com): ")
		if err != nil {
			return err
		}
		pending = append(pending, "portal="+v)
	}
	if len(pending) == 0 {
		return nil
	}
	return configSet(pending)
}
