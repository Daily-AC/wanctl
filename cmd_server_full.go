//go:build !slimagent

package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"wanctl/internal/config"
	"wanctl/internal/limits"
	mcppkg "wanctl/internal/mcp"
	"wanctl/internal/portal"
	"wanctl/internal/relay"
	"wanctl/internal/serverlog"
	"wanctl/internal/transport"
	"wanctl/internal/webfetch"
)

func cmdRelay(args []string) error {
	fs := withHelp(flag.NewFlagSet("relay", flag.ExitOnError))
	addr := fs.String("addr", ":8080", "listen address")
	fs.Parse(args)
	logs := serverlog.NewDefault()
	log.SetOutput(io.MultiWriter(os.Stderr, logs))
	log.SetFlags(log.LstdFlags)

	adminSecret := os.Getenv("WANCTL_ADMIN_SECRET")
	if err := validateAdminSecret(adminSecret); err != nil {
		return err
	}
	var r *relay.Relay
	var pgStore *relay.PGStore
	if dsn := os.Getenv("DATABASE_URL"); dsn != "" {
		pg, err := relay.OpenPG(dsn)
		if err != nil {
			return fmt.Errorf("postgres: %w", err)
		}
		r = relay.New(pg)
		pgStore = pg
		r.SetACL(pg)
		r.SetAuditor(pg)
		r.SetAdmin(pg)
		r.SetDocs(pg)
		log.Print("wanctl relay: token store = postgres (hashed tokens + ACL + audit)")
	} else {
		spec := os.Getenv("WANCTL_TOKENS")
		upstream := os.Getenv("WANCTL_UPSTREAM_RELAY")
		var stores relay.ChainTokenStore
		if spec != "" {
			stores = append(stores, relay.EnvTokenStore(spec))
		}
		if upstream != "" {
			sec := adminSecret
			if sec == "" {
				return fmt.Errorf("WANCTL_UPSTREAM_RELAY needs WANCTL_ADMIN_SECRET (shared with the upstream relay)")
			}
			stores = append(stores, relay.NewUpstreamTokenStore(strings.TrimRight(upstream, "/"), sec))
		}
		if len(stores) == 0 {
			return fmt.Errorf("set DATABASE_URL (postgres), WANCTL_TOKENS=\"token:namespace,...\", or WANCTL_UPSTREAM_RELAY")
		}
		r = relay.New(stores)
		if upstream != "" {
			log.Printf("wanctl relay: token store = env + upstream (%s)", upstream)
		} else {
			log.Print("wanctl relay: token store = env (WANCTL_TOKENS)")
		}
	}
	// The admin secret gates /admin/* (portal access + satellite-relay token
	// resolution). Set it regardless of the token-store backend: a satellite
	// relay may itself be asked to resolve for another one, and the resolve
	// endpoint only needs the token store.
	if adminSecret != "" {
		r.SetAdminSecret(adminSecret)
		log.Print("wanctl relay: admin API enabled (secret-gated)")
	}
	r.SetLogBuffer(logs)
	if pns := os.Getenv("WANCTL_PORTAL_NS"); pns != "" {
		r.SetPortalNS(pns)
	}
	if seedHex := os.Getenv("WANCTL_MCP_SEED"); seedHex != "" {
		seed, err := hex.DecodeString(seedHex)
		if err != nil {
			return fmt.Errorf("WANCTL_MCP_SEED must be hex-encoded: %w", err)
		}
		// The hosted endpoint authenticates with OAuth only (v0.19.0, ADR 0008),
		// and OAuth needs three things: somewhere durable to keep clients and
		// refresh tokens, a public origin to publish as the issuer, and a portal
		// to host the consent page. Without all three nobody could get in, so
		// /mcp says why instead of serving sessions no one can use.
		missing := ""
		switch {
		case pgStore == nil:
			missing = "DATABASE_URL (for OAuth clients and refresh tokens)"
		case os.Getenv("WANCTL_PUBLIC_ORIGIN") == "":
			missing = "WANCTL_PUBLIC_ORIGIN (the OAuth issuer)"
		case os.Getenv("WANCTL_PORTAL") == "":
			missing = "WANCTL_PORTAL (hosts the OAuth consent page)"
		}
		if missing != "" {
			reason := "hosted MCP is off on this relay: it authenticates with OAuth only, which needs " + missing +
				". AI hosts on your own machines can run the local stdio server, `wanctl mcp`."
			log.Print("wanctl relay: " + reason)
			r.SetMCPHandler(mcppkg.Unavailable(reason))
		} else {
			r.SetMCPOAuth(seed, pgStore)
			h, err := mcppkg.Handler(mcppkg.Options{
				Seed:         seed,
				EndpointPath: "/mcp",
				OAuth: &mcppkg.OAuthConfig{
					ResourceMetadataURL: strings.TrimRight(os.Getenv("WANCTL_PUBLIC_ORIGIN"), "/") +
						"/.well-known/oauth-protected-resource",
					Live:   r.ResolveOAuthToken,
					Revoke: r.RevokeOAuthRelayToken,
				},
			})
			if err != nil {
				return fmt.Errorf("mcp handler: %w", err)
			}
			r.SetMCPHandler(h)
			// The MCP server keeps its pinned device identities in this process's
			// memory. Unbinding a device has to reach them, the same way it reaches
			// the portal's own store (ADR 0002).
			r.SetPinForgetter(mcppkg.ForgetPinnedDevice)
			log.Print("wanctl relay: MCP server enabled at /mcp (alias /wanctl-mcp, Streamable HTTP, OAuth; authorize on the portal, tokens at /oauth/token)")
		}
	}
	if seedHex := os.Getenv("WANCTL_WEBFETCH_SEED"); seedHex != "" {
		if pgStore == nil {
			return fmt.Errorf("WebFetch requires DATABASE_URL for durable delegation and job records")
		}
		seed, err := hex.DecodeString(seedHex)
		if err != nil {
			return fmt.Errorf("WANCTL_WEBFETCH_SEED must be hex-encoded")
		}
		publicOrigin := os.Getenv("WANCTL_PUBLIC_ORIGIN")
		relayURL := os.Getenv("WANCTL_WEBFETCH_RELAY_URL")
		if relayURL == "" {
			relayURL = publicOrigin
		}
		h, err := webfetch.New(webfetch.Config{
			Store: pgStore, Jobs: pgStore, Seed: seed,
			PublicOrigin: publicOrigin, RelayURL: relayURL,
			PortalOrigin: os.Getenv("WANCTL_WEBFETCH_PORTAL_ORIGIN"),
		})
		if err != nil {
			return fmt.Errorf("webfetch: %w", err)
		}
		defer h.Close()
		r.SetWebFetchHandler(h)
		log.Print("wanctl relay: WebFetch enabled at /webfetch (owner-approved device delegation)")
	}
	log.Printf("wanctl relay listening on %s", *addr)
	return limits.HTTPServer(*addr, r.Handler()).ListenAndServe()
}

func cmdPortal(args []string) error {
	fs := withHelp(flag.NewFlagSet("portal", flag.ExitOnError))
	addr := fs.String("addr", ":8080", "listen address")
	fs.Parse(args)
	logs := serverlog.NewDefault()
	log.SetOutput(io.MultiWriter(os.Stderr, logs))
	log.SetFlags(log.LstdFlags)
	id, err := transport.LoadOrCreateIdentity()
	if err != nil {
		return err
	}
	known, err := transport.OpenStore("known_servers.json")
	if err != nil {
		return err
	}
	ghClientID := os.Getenv("WANCTL_GITHUB_CLIENT_ID")
	sessionSecret := os.Getenv("WANCTL_SESSION_SECRET")
	if ghClientID != "" {
		// The two login modes must not coexist: with OAuth active the identity
		// header is ignored, and a deployment that sets both is confused about
		// which proxy it trusts.
		if os.Getenv("PORTAL_USER_HEADER") != "" {
			return fmt.Errorf("set either WANCTL_GITHUB_CLIENT_ID (OAuth login) or PORTAL_USER_HEADER (trusted proxy), not both")
		}
		if os.Getenv("WANCTL_GITHUB_CLIENT_SECRET") == "" {
			return fmt.Errorf("WANCTL_GITHUB_CLIENT_ID is set but WANCTL_GITHUB_CLIENT_SECRET is empty")
		}
		if len(sessionSecret) < 32 {
			return fmt.Errorf("WANCTL_SESSION_SECRET must be at least 32 bytes when OAuth login is enabled (have %d)", len(sessionSecret))
		}
	}
	githubTransport, err := portal.GitHubProxyTransport(os.Getenv("WANCTL_GITHUB_PROXY"))
	if err != nil {
		return err
	}
	p := portal.New(portal.Config{
		SMTPAddr:        os.Getenv("WANCTL_SMTP_ADDR"),
		SMTPUser:        os.Getenv("WANCTL_SMTP_USER"),
		SMTPPassword:    os.Getenv("WANCTL_SMTP_PASSWORD"),
		MailFrom:        os.Getenv("WANCTL_MAIL_FROM"),
		GitHubTransport: githubTransport,
		RelayAdminURL:   os.Getenv("RELAY_ADMIN_URL"),
		AdminSecret:     os.Getenv("WANCTL_ADMIN_SECRET"),
		UserHeader:      os.Getenv("PORTAL_USER_HEADER"),

		GitHubClientID:     ghClientID,
		GitHubClientSecret: os.Getenv("WANCTL_GITHUB_CLIENT_SECRET"),
		SessionSecret:      sessionSecret,
		GitHubAuthBase:     os.Getenv("WANCTL_GITHUB_AUTH_BASE"),
		GitHubAPIBase:      os.Getenv("WANCTL_GITHUB_API_BASE"),
		RelayDialURL:       config.EnvOr("WANCTL_RELAY", config.DefaultRelay),
		PortalToken:        os.Getenv("WANCTL_PORTAL_TOKEN"),
		Transport:          envOr("WANCTL_TRANSPORT", "http"),
		Identity:           id,
		Known:              known,
		PublicOrigin:       os.Getenv("PORTAL_PUBLIC_ORIGIN"),
		DebugWhoami:        os.Getenv("PORTAL_DEBUG_WHOAMI") == "1",
	})
	p.SetLogBuffer(logs)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	p.Start(ctx)
	defer p.Close()
	loginMode := "header " + strconv.Quote(envOr("PORTAL_USER_HEADER", "X-Auth-Request-Email"))
	if ghClientID != "" {
		loginMode = "github oauth (client " + ghClientID + ")"
	}
	log.Printf("wanctl portal on %s\n  identity:      %s\n  login:         %s\n  relay(admin):  %q\n  relay(dial):   %q",
		*addr, id.Fingerprint, loginMode,
		os.Getenv("RELAY_ADMIN_URL"), os.Getenv("WANCTL_RELAY"))
	server := limits.HTTPServer(*addr, p.Handler())
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
