package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"wanctl/internal/protocol"
)

const docsHelp = `wanctl docs subcommands:
  ls [--group SLUG]                          list articles
  get <slug>                                 print body to stdout
  new --slug S --title T --group G [--file F | --editor | < stdin]
  edit <slug> [--file F | --editor | < stdin]
  rm <slug>
  groups                                     list groups
  group new --slug S --title T [--position N]
  group rm <slug>`

// cmdDocs manages relay documentation articles and groups.
func cmdDocs(ctx context.Context, args []string) error {
	return dispatchSubcmd(args, docsHelp, nil, map[string]func([]string) error{
		"ls":     func(rest []string) error { return docsList(ctx, rest) },
		"get":    func(rest []string) error { return docsGet(ctx, rest) },
		"new":    func(rest []string) error { return docsNew(ctx, rest) },
		"edit":   func(rest []string) error { return docsEdit(ctx, rest) },
		"rm":     func(rest []string) error { return docsRm(ctx, rest) },
		"groups": func([]string) error { return docsGroupsList(ctx) },
		"group":  func(rest []string) error { return docsGroupSub(ctx, rest) },
	})
}

func docsList(ctx context.Context, args []string) error {
	fs := exitFlagSet("docs ls")
	group := fs.String("group", "", "filter by group slug")
	fs.Parse(args)
	var tree struct{ Groups []protocol.DocGroup }
	if err := relayGET(ctx, "/docs/tree.json", &tree); err != nil {
		return err
	}
	any := false
	for _, g := range tree.Groups {
		if *group != "" && g.Slug != *group {
			continue
		}
		fmt.Printf("[%s] %s\n", g.Slug, g.Title)
		for _, a := range g.Articles {
			fmt.Printf("  %-30s  %s\n", a.Slug, a.Title)
			any = true
		}
	}
	if !any {
		fmt.Println("(没有文章)")
	}
	return nil
}

func docsGet(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: wanctl docs get <slug>")
	}
	var a protocol.DocArticle
	if err := relayGET(ctx, "/docs/"+args[0]+".json", &a); err != nil {
		return err
	}
	fmt.Print(a.Body)
	if !strings.HasSuffix(a.Body, "\n") {
		fmt.Println()
	}
	return nil
}

func docsNew(ctx context.Context, args []string) error {
	fs := exitFlagSet("docs new")
	slug := fs.String("slug", "", "URL slug (unique)")
	title := fs.String("title", "", "human title")
	group := fs.String("group", "", "group slug")
	pos := fs.Int("position", 0, "sort order within group")
	file := fs.String("file", "", "read body from this file")
	editor := fs.Bool("editor", false, "open $EDITOR to write the body")
	fs.Parse(args)
	if *slug == "" || *title == "" {
		return fmt.Errorf("usage: wanctl docs new --slug S --title T [--group G] [--file F | --editor | < stdin]")
	}
	body, err := loadBody(*file, *editor, "# "+*title+"\n\n")
	if err != nil {
		return err
	}
	return relayPOST(ctx, "/docs/articles", map[string]any{
		"slug": *slug, "title": *title, "group_slug": *group, "position": *pos, "body": body,
	})
}

func docsEdit(ctx context.Context, args []string) error {
	fs := exitFlagSet("docs edit")
	file := fs.String("file", "", "read body from this file")
	editor := fs.Bool("editor", false, "open $EDITOR to edit the body")
	title := fs.String("title", "", "new title (default: keep existing)")
	group := fs.String("group", "", "move to this group (default: keep)")
	pos := fs.Int("position", -1, "new position (default: keep)")
	fs.Parse(args)
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: wanctl docs edit <slug> [--file F | --editor | < stdin] [--title T] [--group G] [--position N]")
	}
	slug := fs.Arg(0)
	var a protocol.DocArticle
	if err := relayGET(ctx, "/docs/"+slug+".json", &a); err != nil {
		return fmt.Errorf("查询原文章失败: %w", err)
	}
	newBody, err := loadBody(*file, *editor, a.Body)
	if err != nil {
		return err
	}
	if *title != "" {
		a.Title = *title
	}
	if *group != "" {
		a.GroupSlug = *group
		a.GroupID = 0
	}
	if *pos >= 0 {
		a.Position = *pos
	}
	a.Body = newBody
	return relayPOST(ctx, "/docs/articles", map[string]any{
		"slug": a.Slug, "title": a.Title, "group_slug": a.GroupSlug,
		"position": a.Position, "body": a.Body,
	})
}

func docsRm(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: wanctl docs rm <slug>")
	}
	return relayPOST(ctx, "/docs/articles/delete", map[string]string{"slug": args[0]})
}

func docsGroupsList(ctx context.Context) error {
	var tree struct{ Groups []protocol.DocGroup }
	if err := relayGET(ctx, "/docs/tree.json", &tree); err != nil {
		return err
	}
	if len(tree.Groups) == 0 {
		fmt.Println("(没有分组)")
		return nil
	}
	for _, g := range tree.Groups {
		fmt.Printf("%-3d %-20s %s\n", g.Position, g.Slug, g.Title)
	}
	return nil
}

func docsGroupSub(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: wanctl docs group [new|rm] ...")
	}
	switch args[0] {
	case "new":
		fs := exitFlagSet("docs group new")
		slug := fs.String("slug", "", "URL slug (unique)")
		title := fs.String("title", "", "human title")
		pos := fs.Int("position", 0, "sort order")
		fs.Parse(args[1:])
		if *slug == "" || *title == "" {
			return fmt.Errorf("usage: wanctl docs group new --slug S --title T [--position N]")
		}
		return relayPOST(ctx, "/docs/groups", map[string]any{
			"slug": *slug, "title": *title, "position": *pos,
		})
	case "rm":
		if len(args) != 2 {
			return fmt.Errorf("usage: wanctl docs group rm <slug>")
		}
		return relayPOST(ctx, "/docs/groups/delete", map[string]string{"slug": args[1]})
	default:
		return fmt.Errorf("usage: wanctl docs group [new|rm] ...")
	}
}

// loadBody resolves article body from --file, --editor, or piped stdin.
func loadBody(file string, editor bool, seed string) (string, error) {
	switch {
	case file != "":
		b, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("read %s: %w", file, err)
		}
		return string(b), nil
	case editor:
		ed := orDefault(os.Getenv("EDITOR"), "vi")
		f, err := os.CreateTemp("", "wanctl-doc-*.md")
		if err != nil {
			return "", err
		}
		tmp := f.Name()
		defer os.Remove(tmp)
		_, werr := f.WriteString(seed)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return "", werr
		}
		cmd := exec.Command(ed, tmp)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("editor exited: %w", err)
		}
		b, err := os.ReadFile(tmp)
		return string(b), err
	default:
		st, _ := os.Stdin.Stat()
		if st.Mode()&os.ModeCharDevice != 0 {
			return "", fmt.Errorf("缺少正文：用 --file、--editor 或管道把 markdown 喂进来")
		}
		b, err := io.ReadAll(os.Stdin)
		return string(b), err
	}
}
