package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"wanctl/internal/metrics"
)

func TestPGTelemetryMigration018AndBackwardCompat(t *testing.T) {
	db := deviceIDTestDB(t)
	pre018FS, has018 := migrationPrefixFS(t, 17)
	if !has018 {
		t.Fatal("expected migration version >= 18 in embedded migrationFiles")
	}
	if err := runMigrations(db, pre018FS); err != nil {
		t.Fatalf("apply migrations through 17: %v", err)
	}
	if err := runMigrations(db, migrationFiles); err != nil {
		t.Fatalf("upgrade through migration 18: %v", err)
	}

	// Verify v0.31.0 style INSERT INTO users without telemetry columns succeeds with defaults.
	var enabled bool
	var updatedAt *time.Time
	err := db.QueryRow(
		`INSERT INTO users (provider, provider_subject, namespace, name, role)
		 VALUES ('github', '1001', 'alice', 'Alice', 'admin')
		 RETURNING telemetry_enabled, telemetry_updated_at`,
	).Scan(&enabled, &updatedAt)
	if err != nil {
		t.Fatalf("v0.31.0-compatible user insert failed: %v", err)
	}
	if enabled || updatedAt != nil {
		t.Fatalf("default telemetry pref = (%v, %v), want (false, nil)", enabled, updatedAt)
	}
}

func TestPGTelemetryIngestDedupeRollupAndRetention(t *testing.T) {
	db := deviceIDTestDB(t)
	if err := runMigrations(db, migrationFiles); err != nil {
		t.Fatalf("runMigrations: %v", err)
	}
	p := &PGStore{db: db}
	if _, _, err := p.ResolveIdentity("github", "2001", "alice", "Alice", ""); err != nil {
		t.Fatalf("ResolveIdentity alice: %v", err)
	}

	ctx := context.Background()
	now := time.Date(2026, 12, 7, 15, 30, 0, 0, time.UTC)
	recent := makeSampleTelemetryEvents(now)
	route := recent[len(recent)-1]
	route.Routing.LANDetail = &metrics.LANDetail{TicketMS: 10, DirectMS: 5, DialAttempts: 1, AckOK: true}

	// First ingest inserts all 5 events.
	inserted, err := p.IngestTelemetry(ctx, "alice", "dev-1", recent)
	if err != nil {
		t.Fatalf("IngestTelemetry initial: %v", err)
	}
	if inserted != len(recent) {
		t.Fatalf("inserted = %d, want %d", inserted, len(recent))
	}

	// Extended routing remains in the existing JSONB payload. The public
	// counters and deduplication key are unchanged.
	var raw []byte
	if err := db.QueryRow("SELECT payload FROM telemetry_events WHERE namespace=$1 AND event_id=$2", "alice", route.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	stored, err := metrics.DecodeStrictEvent(raw)
	if err != nil || stored.Routing == nil || stored.Routing.LANDetail == nil || *stored.Routing.LANDetail != *route.Routing.LANDetail {
		t.Fatal("stored LAN detail did not round-trip through strict decoding")
	}

	// Duplicate retry + 1 new event must only insert and roll up the 1 new event.
	retryBatch := append([]metrics.Event{}, recent...)
	retryBatch = append(retryBatch, metrics.Event{
		ID: "ev-sess-new", TS: now.Add(-5 * time.Minute), Group: metrics.GroupSession,
		Role: metrics.RoleClient, OS: "darwin", Arch: "arm64", Ver: "v0.32.0",
		Session: &metrics.SessionEvent{Path: metrics.PathLAN, DialMS: 10, TLSMS: 15, FirstByteMS: 25},
	})
	inserted2, err := p.IngestTelemetry(ctx, "alice", "dev-1", retryBatch)
	if err != nil {
		t.Fatalf("IngestTelemetry retry: %v", err)
	}
	if inserted2 != 1 {
		t.Fatalf("retry inserted = %d, want 1", inserted2)
	}

	report24h, err := p.QueryTelemetryMetrics(ctx, "alice", now.Add(-24*time.Hour), now)
	if err != nil {
		t.Fatalf("QueryTelemetryMetrics 24h: %v", err)
	}
	if report24h.TotalEvents != 6 || report24h.SessionCount != 3 || report24h.SessionOK != 2 || report24h.SessionErr != 1 {
		t.Fatalf("24h report counts mismatch: %+v", report24h.StatsSummary)
	}
	if report24h.BytesRaw != 8_000_000 || report24h.BytesWire != 4_000_000 || report24h.HedgeSent != 2 || report24h.HedgeWon != 1 {
		t.Fatalf("24h transfer rollup mismatch: %+v", report24h.StatsSummary)
	}

	// Insert an 8-day-old event (beyond 7d raw retention, within 90d hourly) and a 95-day-old event.
	old8d := metrics.Event{
		ID: "ev-8d", TS: now.Add(-8 * 24 * time.Hour), Group: metrics.GroupTransfer,
		Role: metrics.RoleClient, OS: "linux", Arch: "amd64", Ver: "v0.32.0",
		Transfer: &metrics.TransferEvent{
			Dir: metrics.DirUp, Path: metrics.PathRelayHTTP,
			BytesRaw: 1_000_000, BytesWire: 500_000, DurationMS: 1000,
		},
	}
	old95d := metrics.Event{
		ID: "ev-95d", TS: now.Add(-95 * 24 * time.Hour), Group: metrics.GroupSession,
		Role: metrics.RoleClient, OS: "linux", Arch: "amd64", Ver: "v0.32.0",
		Session: &metrics.SessionEvent{Path: metrics.PathRelayHTTP, DialMS: 50},
	}
	if _, err := p.IngestTelemetry(ctx, "alice", "dev-1", []metrics.Event{old8d, old95d}); err != nil {
		t.Fatalf("IngestTelemetry old events: %v", err)
	}

	evDel, hrDel, err := p.SweepTelemetryRetention(ctx, now)
	if err != nil {
		t.Fatalf("SweepTelemetryRetention: %v", err)
	}
	if evDel != 2 || hrDel != 1 {
		t.Fatalf("SweepTelemetryRetention deleted = (%d events, %d hourly), want (2, 1)", evDel, hrDel)
	}

	// 30d window sees the 6 recent events + the 8d-old hourly rollup (7 total), excluding the swept 95d bucket.
	report30d, err := p.QueryTelemetryMetrics(ctx, "", now.Add(-30*24*time.Hour), now)
	if err != nil {
		t.Fatalf("QueryTelemetryMetrics 30d: %v", err)
	}
	if report30d.TotalEvents != 7 || report30d.BytesRaw != 9_000_000 {
		t.Fatalf("30d report after sweep = %+v, want TotalEvents=7 BytesRaw=9000000", report30d.StatsSummary)
	}
}

func TestPGTelemetryPrefReconciliation(t *testing.T) {
	db := deviceIDTestDB(t)
	if err := runMigrations(db, migrationFiles); err != nil {
		t.Fatalf("runMigrations: %v", err)
	}
	p := &PGStore{db: db}
	if _, _, err := p.ResolveIdentity("github", "3001", "alice", "Alice", ""); err != nil {
		t.Fatalf("ResolveIdentity alice: %v", err)
	}

	ctx := context.Background()
	pref, found, err := p.GetTelemetryPref(ctx, "alice")
	if err != nil || !found || pref.Enabled || pref.UpdatedAt != nil {
		t.Fatalf("initial pref = (%+v, found=%v, err=%v)", pref, found, err)
	}

	t1 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	if pref, err := p.SetTelemetryPref(ctx, "alice", true, t1, false); err != nil || !pref.Enabled {
		t.Fatalf("enable at t1 = (%+v, err=%v)", pref, err)
	}
	if pref, err := p.SetTelemetryPref(ctx, "alice", false, t2, true); err != nil || pref.Enabled {
		t.Fatalf("disable at t2 = (%+v, err=%v)", pref, err)
	}
	// Stale t1 write must not override t2.
	if pref, err := p.SetTelemetryPref(ctx, "alice", true, t1, false); err != nil || pref.Enabled {
		t.Fatalf("stale t1 write overrode t2: %+v, err=%v", pref, err)
	}
	if _, err := p.SetTelemetryPref(ctx, "nonexistent", true, t2, true); !errors.Is(err, ErrNoSuchUser) {
		t.Fatalf("unknown user err = %v, want ErrNoSuchUser", err)
	}
}

func TestPGConfirmedContactEmails(t *testing.T) {
	db := deviceIDTestDB(t)
	if err := runMigrations(db, migrationFiles); err != nil {
		t.Fatalf("runMigrations: %v", err)
	}
	p := &PGStore{db: db}
	if _, _, err := p.ResolveIdentity("github", "4001", "alice", "Alice", ""); err != nil {
		t.Fatalf("ResolveIdentity alice: %v", err)
	}
	// Invite secondary users after alice is admitted as the initial admin.
	for _, login := range []string{"bob", "carol", "dave"} {
		if _, err := p.CreateInvite(login); err != nil {
			t.Fatalf("CreateInvite %s: %v", login, err)
		}
	}
	if _, _, err := p.ResolveIdentity("github", "4002", "bob", "Bob", ""); err != nil {
		t.Fatalf("ResolveIdentity bob: %v", err)
	}
	if _, _, err := p.ResolveIdentity("github", "4003", "carol", "Carol", ""); err != nil {
		t.Fatalf("ResolveIdentity carol: %v", err)
	}
	if _, _, err := p.ResolveIdentity("github", "4004", "dave", "Dave", ""); err != nil {
		t.Fatalf("ResolveIdentity dave: %v", err)
	}

	// Seed contact_emails directly to cover confirmed, unconfirmed, disabled, and noreply cases.
	for _, stmt := range []string{
		`INSERT INTO contact_emails (provider, subject, address, confirmed_at) VALUES ('github', '4001', 'alice@example.com', now())`,
		`INSERT INTO contact_emails (provider, subject, address, confirmed_at) VALUES ('github', '4002', 'bob@example.com', NULL)`,
		`INSERT INTO contact_emails (provider, subject, address, confirmed_at) VALUES ('github', '4003', 'carol@example.com', now())`,
		`INSERT INTO contact_emails (provider, subject, address, confirmed_at) VALUES ('github', '4004', 'dave@users.noreply.github.com', now())`,
		`UPDATE users SET disabled_at = now() WHERE namespace = 'carol'`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}

	r := New(p)
	r.SetAdminSecret("adm-sec")
	r.SetAdmin(p)
	defer r.Close()

	req := httptest.NewRequest(http.MethodGet, "/admin/contact-emails/confirmed", nil)
	req.Header.Set("X-Admin-Secret", "adm-sec")
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/contact-emails/confirmed = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var out struct {
		Recipients []ConfirmedContactRecipient `json:"recipients"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Recipients) != 1 || out.Recipients[0].Namespace != "alice" || out.Recipients[0].Address != "alice@example.com" {
		t.Fatalf("recipients = %+v, want only alice@example.com", out.Recipients)
	}
}
