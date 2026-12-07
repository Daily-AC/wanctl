//go:build !slimagent

package main

import (
	"context"
	"encoding/hex"
	"errors"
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
	"wanctl/internal/mcpauth"
	"wanctl/internal/portal"
	"wanctl/internal/protocol"
	"wanctl/internal/relay"
	"wanctl/internal/serverlog"
	"wanctl/internal/transport"
	"wanctl/internal/webfetch"
)

func initServerLogs() *serverlog.Buffer {
	logs := serverlog.NewDefault()
	log.SetOutput(io.MultiWriter(os.Stderr, logs))
	log.SetFlags(log.LstdFlags)
	return logs
}

func cmdRelay(args []string) error {
	fs := exitFlagSet("relay")
	addr := fs.String("addr", ":8080", "listen address")
	fs.Parse(args)
	logs := initServerLogs()

	adminSecret := os.Getenv("WANCTL_ADMIN_SECRET")
	if err := validateAdminSecret(adminSecret); err != nil {
		return err
	}
	var r *relay.Relay
	var pgStore *relay.PGStore
	upstream := strings.TrimRight(strings.TrimSpace(os.Getenv("WANCTL_UPSTREAM_RELAY")), "/")
	nodeID := strings.ToLower(strings.TrimSpace(os.Getenv("WANCTL_NODE_ID")))
	if nodeID != "" && !protocol.ValidNodeID(nodeID) {
		return fmt.Errorf("invalid WANCTL_NODE_ID %q (want [a-z0-9][a-z0-9_-]*)", nodeID)
	}
	nodeRegion := strings.TrimSpace(os.Getenv("WANCTL_NODE_REGION"))
	publicURL := config.EnvOr("WANCTL_PUBLIC_URL", os.Getenv("WANCTL_PUBLIC_ORIGIN"))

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
		var stores relay.ChainTokenStore
		if spec != "" {
			stores = append(stores, relay.EnvTokenStore(spec))
		}
		if upstream != "" {
			if adminSecret == "" {
				return fmt.Errorf("WANCTL_UPSTREAM_RELAY needs WANCTL_ADMIN_SECRET (shared with the upstream relay)")
			}
			stores = append(stores, relay.NewUpstreamTokenStore(upstream, adminSecret))
		}
		if len(stores) == 0 {
			return fmt.Errorf("set DATABASE_URL (postgres), WANCTL_TOKENS=\"token:namespace,...\", or WANCTL_UPSTREAM_RELAY")
		}
		r = relay.New(stores)
		if upstream != "" {
			r.SetUpstreamRelay(upstream, adminSecret)
			log.Printf("wanctl relay: token store = env + upstream (%s)", upstream)
		} else {
			log.Print("wanctl relay: token store = env (WANCTL_TOKENS)")
		}
	}
	defer r.Close()
	r.SetNodeInfo(nodeID, nodeRegion, publicURL)
	// Enable /admin/* regardless of token-store backend so satellite relays can resolve tokens too.
	if adminSecret != "" {
		r.SetAdminSecret(adminSecret)
		log.Print("wanctl relay: admin API enabled (secret-gated)")
	}
	if upstream != "" && pgStore == nil {
		if nodeID != "" && publicURL != "" {
			r.StartSatellite()
			defer r.StopSatellite()
			log.Printf("wanctl relay: satellite node %q (%s) registering with %s", nodeID, publicURL, upstream)
		} else {
			log.Print("wanctl relay: satellite running without directory registration (set both WANCTL_NODE_ID and WANCTL_PUBLIC_URL to advertise in /nodes)")
		}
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
		if len(seed) < mcpauth.MinSeedBytes {
			return fmt.Errorf("WANCTL_MCP_SEED must be at least %d bytes (%d hex characters), got %d bytes", mcpauth.MinSeedBytes, mcpauth.MinSeedBytes*2, len(seed))
		}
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
		relayURL := orDefault(os.Getenv("WANCTL_WEBFETCH_RELAY_URL"), publicOrigin)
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
	fs := exitFlagSet("portal")
	addr := fs.String("addr", ":8080", "listen address")
	fs.Parse(args)
	logs := initServerLogs()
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
		SMTPAddr:           os.Getenv("WANCTL_SMTP_ADDR"),
		SMTPUser:           os.Getenv("WANCTL_SMTP_USER"),
		SMTPPassword:       os.Getenv("WANCTL_SMTP_PASSWORD"),
		MailFrom:           os.Getenv("WANCTL_MAIL_FROM"),
		GitHubTransport:    githubTransport,
		RelayAdminURL:      os.Getenv("RELAY_ADMIN_URL"),
		AdminSecret:        os.Getenv("WANCTL_ADMIN_SECRET"),
		UserHeader:         os.Getenv("PORTAL_USER_HEADER"),
		GitHubClientID:     ghClientID,
		GitHubClientSecret: os.Getenv("WANCTL_GITHUB_CLIENT_SECRET"),
		SessionSecret:      sessionSecret,
		GitHubAuthBase:     os.Getenv("WANCTL_GITHUB_AUTH_BASE"),
		GitHubAPIBase:      os.Getenv("WANCTL_GITHUB_API_BASE"),
		RelayDialURL:       config.EnvOr("WANCTL_RELAY", config.DefaultRelay),
		PortalToken:        os.Getenv("WANCTL_PORTAL_TOKEN"),
		Transport:          config.EnvOr("WANCTL_TRANSPORT", "http"),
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
	loginMode := "header " + strconv.Quote(config.EnvOr("PORTAL_USER_HEADER", "X-Auth-Request-Email"))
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
