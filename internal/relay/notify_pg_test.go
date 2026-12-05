package relay

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"wanctl/internal/transport"
)

func TestPGNotifyWebhookLifecycleAndIsolation(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)

	// Absent namespace returns defaultNotifyWebhook values with found=false.
	def, found, err := p.GetNotifyWebhook("alice")
	if err != nil || found {
		t.Fatalf("absent GetNotifyWebhook = (%+v, %v, %v)", def, found, err)
	}
	if def.Namespace != "alice" || def.URL != "" || def.Format != "json" || def.Keyword != "" || def.Secret != "" ||
		!def.OnApproval || def.OnExec || !def.OnLifecycle || !def.OnSecurity || !def.ExecFailuresOnly ||
		def.IncludeDetail || !def.UpdatedAt.IsZero() {
		t.Fatalf("unexpected defaults: %+v", def)
	}

	// Insert non-default webhook using synthetic secret.
	want := NotifyWebhook{
		Namespace:        "alice",
		URL:              "https://hooks.example.test/wanctl/alice-1",
		Format:           "lark",
		Keyword:          "wanctl-alert",
		Secret:           "wcs_notify_secret_alpha",
		OnApproval:       false,
		OnExec:           true,
		OnLifecycle:      false,
		OnSecurity:       false,
		ExecFailuresOnly: false,
		IncludeDetail:    true,
	}
	inserted, err := p.UpsertNotifyWebhook(want)
	if err != nil {
		t.Fatalf("UpsertNotifyWebhook insert: %v", err)
	}
	if inserted.UpdatedAt.IsZero() {
		t.Fatal("inserted UpdatedAt is zero")
	}
	want.UpdatedAt = inserted.UpdatedAt
	if inserted != want {
		t.Fatalf("inserted = %+v, want %+v", inserted, want)
	}

	got, found, err := p.GetNotifyWebhook("alice")
	if err != nil || !found || !got.UpdatedAt.Equal(inserted.UpdatedAt) {
		t.Fatalf("GetNotifyWebhook(alice) = (%+v, %v, %v)", got, found, err)
	}
	gotCmp, insCmp := got, inserted
	gotCmp.UpdatedAt, insCmp.UpdatedAt = time.Time{}, time.Time{}
	if gotCmp != insCmp {
		t.Fatalf("GetNotifyWebhook(alice) fields = %+v, want %+v", got, inserted)
	}
	if _, bobFound, err := p.GetNotifyWebhook("bob"); err != nil || bobFound {
		t.Fatalf("namespace leak to bob: found=%v err=%v", bobFound, err)
	}

	// JSON tags must keep Namespace and Secret out of serialized output.
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "wcs_notify_secret_alpha") || strings.Contains(string(raw), `"namespace"`) {
		t.Fatalf("NotifyWebhook JSON leaked private fields: %s", raw)
	}

	// Conflict update overwrites all mutable columns (including false/empty values) and bumps updated_at.
	backdated := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	exec(`UPDATE notify_webhook SET updated_at = $1 WHERE namespace = 'alice'`, backdated)
	updatedReq := NotifyWebhook{
		Namespace:        "alice",
		URL:              "https://hooks.example.test/wanctl/alice-2",
		Format:           "json",
		Keyword:          "",
		Secret:           "",
		OnApproval:       true,
		OnExec:           false,
		OnLifecycle:      true,
		OnSecurity:       true,
		ExecFailuresOnly: true,
		IncludeDetail:    false,
	}
	updated, err := p.UpsertNotifyWebhook(updatedReq)
	if err != nil {
		t.Fatalf("UpsertNotifyWebhook update: %v", err)
	}
	if !updated.UpdatedAt.After(backdated) {
		t.Fatalf("updated_at did not advance: got %v, backdated %v", updated.UpdatedAt, backdated)
	}
	updatedReq.UpdatedAt = updated.UpdatedAt
	if updated != updatedReq {
		t.Fatalf("updated = %+v, want %+v", updated, updatedReq)
	}
	if n := countRows(t, p, `SELECT count(*) FROM notify_webhook WHERE namespace='alice'`); n != 1 {
		t.Fatalf("row count after conflict upsert = %d, want 1", n)
	}

	// Delete removes only the targeted namespace and is a no-op when absent.
	if _, err := p.UpsertNotifyWebhook(NotifyWebhook{Namespace: "bob", URL: "https://hooks.example.test/wanctl/bob", Format: "json"}); err != nil {
		t.Fatal(err)
	}
	if err := p.DeleteNotifyWebhook("alice"); err != nil {
		t.Fatalf("DeleteNotifyWebhook(alice): %v", err)
	}
	if afterDel, found, err := p.GetNotifyWebhook("alice"); err != nil || found || afterDel.Format != "json" || afterDel.URL != "" {
		t.Fatalf("after delete = (%+v, %v, %v)", afterDel, found, err)
	}
	if _, bobFound, err := p.GetNotifyWebhook("bob"); err != nil || !bobFound {
		t.Fatalf("delete alice touched bob: found=%v err=%v", bobFound, err)
	}
	if err := p.DeleteNotifyWebhook("absent"); err != nil {
		t.Fatalf("DeleteNotifyWebhook(absent): %v", err)
	}

	// Re-insert after delete succeeds; direct SQL duplicate triggers notify_webhook_pkey.
	if _, err := p.UpsertNotifyWebhook(NotifyWebhook{Namespace: "alice", URL: "https://hooks.example.test/wanctl/alice-3", Format: "json"}); err != nil {
		t.Fatalf("re-insert after delete: %v", err)
	}
	_, err = db.Exec(`INSERT INTO notify_webhook (namespace, url) VALUES ('bob', 'https://hooks.example.test/dup')`)
	assertPGErrorCode(t, err, "23505", "notify_webhook_pkey")
}

func TestPGDeviceNotifyLifecycleAndIsolation(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)

	absent, found, err := p.GetDeviceNotify("alice", "dev-1")
	if err != nil || found || absent.Namespace != "alice" || absent.Device != "dev-1" || absent.Enabled || !absent.UpdatedAt.IsZero() {
		t.Fatalf("absent GetDeviceNotify = (%+v, %v, %v)", absent, found, err)
	}

	on, err := p.UpsertDeviceNotify(DeviceNotify{Namespace: "alice", Device: "dev-1", Enabled: true})
	if err != nil || !on.Enabled || on.UpdatedAt.IsZero() {
		t.Fatalf("UpsertDeviceNotify enable = (%+v, %v)", on, err)
	}
	if got, found, err := p.GetDeviceNotify("alice", "dev-1"); err != nil || !found || !got.Enabled {
		t.Fatalf("GetDeviceNotify enabled = (%+v, %v, %v)", got, found, err)
	}

	// Isolation across namespaces and across devices within one namespace.
	if _, found, err := p.GetDeviceNotify("bob", "dev-1"); err != nil || found {
		t.Fatalf("bob saw alice's device_notify: found=%v err=%v", found, err)
	}
	if _, found, err := p.GetDeviceNotify("alice", "dev-2"); err != nil || found {
		t.Fatalf("dev-2 saw dev-1's device_notify: found=%v err=%v", found, err)
	}
	if _, err := p.UpsertDeviceNotify(DeviceNotify{Namespace: "bob", Device: "dev-1", Enabled: false}); err != nil {
		t.Fatal(err)
	}

	backdated := time.Date(2025, 2, 2, 0, 0, 0, 0, time.UTC)
	exec(`UPDATE device_notify SET updated_at = $1 WHERE namespace='alice' AND device='dev-1'`, backdated)
	off, err := p.UpsertDeviceNotify(DeviceNotify{Namespace: "alice", Device: "dev-1", Enabled: false})
	if err != nil || off.Enabled || !off.UpdatedAt.After(backdated) {
		t.Fatalf("UpsertDeviceNotify disable = (%+v, %v)", off, err)
	}
	if n := countRows(t, p, `SELECT count(*) FROM device_notify`); n != 2 {
		t.Fatalf("device_notify row count = %d, want 2", n)
	}

	_, err = db.Exec(`INSERT INTO device_notify (namespace, device, enabled) VALUES ('alice', 'dev-1', true)`)
	assertPGErrorCode(t, err, "23505", "device_notify_pkey")
}

func TestPGNotifyHealthTransitionsAndIsolation(t *testing.T) {
	p, db, _ := pgDeviceIDStore(t)

	if _, found, err := p.GetNotifyHealth("alice", "dev-1"); err != nil || found {
		t.Fatalf("absent GetNotifyHealth = (found=%v, err=%v)", found, err)
	}

	t1 := time.Date(2026, 7, 1, 10, 0, 0, 123456000, time.UTC)
	if err := p.RecordNotifyHealth(NotifyHealth{
		Namespace: "alice", Device: "dev-1", AttemptedAt: t1,
		Result: "failure", HTTPStatus: 502, ProviderCode: "bad_gw",
		Error: "upstream 502", ConsecutiveFailures: 1,
	}); err != nil {
		t.Fatalf("first failure: %v", err)
	}
	got, found, err := p.GetNotifyHealth("alice", "dev-1")
	if err != nil || !found || !got.AttemptedAt.Equal(t1) || got.Result != "failure" ||
		got.HTTPStatus != 502 || got.ProviderCode != "bad_gw" || got.Error != "upstream 502" || got.ConsecutiveFailures != 1 {
		t.Fatalf("after first failure = (%+v, %v, %v)", got, found, err)
	}

	// Second failure: ON CONFLICT increments stored counter (+1) regardless of EXCLUDED.consecutive_failures.
	t2 := t1.Add(time.Minute)
	if err := p.RecordNotifyHealth(NotifyHealth{
		Namespace: "alice", Device: "dev-1", AttemptedAt: t2,
		Result: "failure", HTTPStatus: 503, ProviderCode: "unavail",
		Error: "upstream 503", ConsecutiveFailures: 99,
	}); err != nil {
		t.Fatalf("second failure: %v", err)
	}
	got, found, err = p.GetNotifyHealth("alice", "dev-1")
	if err != nil || !found || !got.AttemptedAt.Equal(t2) || got.HTTPStatus != 503 || got.ConsecutiveFailures != 2 {
		t.Fatalf("after second failure = (%+v, %v, %v)", got, found, err)
	}

	// Any non-'success' result increments; text column stores >512-byte messages without SQL error.
	t3 := t2.Add(time.Minute)
	longErr := strings.Repeat("e", 700)
	if err := p.RecordNotifyHealth(NotifyHealth{
		Namespace: "alice", Device: "dev-1", AttemptedAt: t3,
		Result: "timeout", Error: longErr, ConsecutiveFailures: 1,
	}); err != nil {
		t.Fatalf("timeout failure: %v", err)
	}
	got, found, err = p.GetNotifyHealth("alice", "dev-1")
	if err != nil || !found || got.ConsecutiveFailures != 3 || len(got.Error) != 700 {
		t.Fatalf("after third failure = (cf=%d errLen=%d found=%v err=%v)", got.ConsecutiveFailures, len(got.Error), found, err)
	}

	// Summary helper redacts URL/secret and caps length at 512 bytes when persisted.
	cfg := NotifyWebhook{
		URL:    "https://hooks.example.test/wfd_path_token_01?token=wfd_query_01",
		Secret: "wcs_hmac_secret_01",
	}
	redacted := deliveryTextSummary(cfg, "failed "+cfg.URL+" secret="+cfg.Secret+" "+strings.Repeat("x", 600))
	if len(redacted) > 512 || strings.Contains(redacted, "wfd_path_token_01") || strings.Contains(redacted, "wcs_hmac_secret_01") {
		t.Fatalf("deliveryTextSummary leaked or exceeded 512 bytes: len=%d val=%q", len(redacted), redacted)
	}
	if err := p.RecordNotifyHealth(NotifyHealth{
		Namespace: "alice", Device: relayNotifyHealthDevice, AttemptedAt: t3,
		Result: "failure", Error: redacted, ConsecutiveFailures: 1,
	}); err != nil {
		t.Fatalf("account-level health: %v", err)
	}
	acctHealth, found, err := p.GetNotifyHealth("alice", relayNotifyHealthDevice)
	if err != nil || !found || acctHealth.Device != "" || acctHealth.Error != redacted || acctHealth.ConsecutiveFailures != 1 {
		t.Fatalf("account-level health readback = (%+v, %v, %v)", acctHealth, found, err)
	}

	// Success resets consecutive_failures to 0 regardless of passed ConsecutiveFailures.
	t4 := t3.Add(time.Minute)
	if err := p.RecordNotifyHealth(NotifyHealth{
		Namespace: "alice", Device: "dev-1", AttemptedAt: t4,
		Result: "success", HTTPStatus: 200, ProviderCode: "0", Error: "", ConsecutiveFailures: 5,
	}); err != nil {
		t.Fatalf("success record: %v", err)
	}
	got, found, err = p.GetNotifyHealth("alice", "dev-1")
	if err != nil || !found || got.Result != "success" || got.HTTPStatus != 200 || got.Error != "" || got.ConsecutiveFailures != 0 || !got.AttemptedAt.Equal(t4) {
		t.Fatalf("after success = (%+v, %v, %v)", got, found, err)
	}

	// Failure after reset starts back at 1.
	t5 := t4.Add(time.Minute)
	if err := p.RecordNotifyHealth(NotifyHealth{
		Namespace: "alice", Device: "dev-1", AttemptedAt: t5,
		Result: "failure", HTTPStatus: 500, Error: "boom", ConsecutiveFailures: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if got, _, err := p.GetNotifyHealth("alice", "dev-1"); err != nil || got.ConsecutiveFailures != 1 {
		t.Fatalf("after post-reset failure = (%+v, %v), want ConsecutiveFailures=1", got, err)
	}

	// Namespace and device isolation + composite PK.
	if _, found, err := p.GetNotifyHealth("bob", "dev-1"); err != nil || found {
		t.Fatalf("bob saw alice's health: found=%v err=%v", found, err)
	}
	if _, found, err := p.GetNotifyHealth("alice", "dev-2"); err != nil || found {
		t.Fatalf("dev-2 saw dev-1's health: found=%v err=%v", found, err)
	}
	_, err = db.Exec(`INSERT INTO notify_health (namespace, device, attempted_at, result) VALUES ('alice', 'dev-1', now(), 'success')`)
	assertPGErrorCode(t, err, "23505", "notify_health_pkey")
}

func TestPGUpsertDeviceCreatedIdempotencyAndUUIDGuard(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)

	fp1 := transport.Fingerprint([]byte("legacy-cert-1"))
	fp2 := transport.Fingerprint([]byte("legacy-cert-2"))
	fpUUID := transport.Fingerprint([]byte("uuid-cert"))
	fpOther := transport.Fingerprint([]byte("other-cert"))

	// First legacy registration reports created=true (xmax = 0).
	if !p.UpsertDeviceCreated("alice", "box-1", fp1) {
		t.Fatal("first UpsertDeviceCreated returned false, want true")
	}
	var displayName, storedFP string
	var usesID bool
	if err := db.QueryRow(`SELECT display_name, fingerprint, uses_device_id FROM devices WHERE owner_namespace='alice' AND device_id='box-1'`).
		Scan(&displayName, &storedFP, &usesID); err != nil || displayName != "box-1" || storedFP != fp1 || usesID {
		t.Fatalf("initial row = (%q, %q, usesID=%v, err=%v)", displayName, storedFP, usesID, err)
	}

	// Re-registration reports created=false, refreshes last_seen, and updates non-empty fingerprint.
	backdated := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	exec(`UPDATE devices SET last_seen = $1 WHERE owner_namespace='alice' AND device_id='box-1'`, backdated)
	if p.UpsertDeviceCreated("alice", "box-1", fp2) {
		t.Fatal("re-registration returned true, want false")
	}
	var lastSeen time.Time
	if err := db.QueryRow(`SELECT fingerprint, last_seen FROM devices WHERE owner_namespace='alice' AND device_id='box-1'`).
		Scan(&storedFP, &lastSeen); err != nil || storedFP != fp2 || !lastSeen.After(backdated) {
		t.Fatalf("updated row = (fp=%q, lastSeen=%v, err=%v)", storedFP, lastSeen, err)
	}

	// Re-registration with empty fingerprint preserves existing fingerprint via COALESCE(NULLIF(...)).
	if p.UpsertDeviceCreated("alice", "box-1", "") {
		t.Fatal("empty-fp re-registration returned true, want false")
	}
	if err := db.QueryRow(`SELECT fingerprint FROM devices WHERE owner_namespace='alice' AND device_id='box-1'`).Scan(&storedFP); err != nil || storedFP != fp2 {
		t.Fatalf("empty fp cleared stored fingerprint: got %q, want %q (err=%v)", storedFP, fp2, err)
	}

	// Initial insert with empty fingerprint stores SQL NULL via NULLIF($3, '').
	if !p.UpsertDeviceCreated("alice", "box-nofp", "") {
		t.Fatal("first insert with empty fp returned false, want true")
	}
	var nullFP sql.NullString
	if err := db.QueryRow(`SELECT fingerprint FROM devices WHERE owner_namespace='alice' AND device_id='box-nofp'`).Scan(&nullFP); err != nil || nullFP.Valid {
		t.Fatalf("empty initial fp = (%+v, %v), want NULL", nullFP, err)
	}

	// Same name in another namespace is a separate device and reports created=true.
	if !p.UpsertDeviceCreated("bob", "box-1", fp1) {
		t.Fatal("same name in bob returned false, want true")
	}

	// UUID-enrolled device (uses_device_id=true) is shielded by WHERE NOT devices.uses_device_id.
	devID := uuid.NewString()
	if created, err := p.RegisterDevice("alice", devID, "Friendly Host", fpUUID); err != nil || !created {
		t.Fatalf("RegisterDevice = (%v, %v)", created, err)
	}
	if p.UpsertDeviceCreated("alice", devID, fpOther) {
		t.Fatal("legacy UpsertDeviceCreated claimed UUID device as created")
	}
	if err := db.QueryRow(`SELECT display_name, fingerprint FROM devices WHERE owner_namespace='alice' AND device_id=$1`, devID).
		Scan(&displayName, &storedFP); err != nil || displayName != "Friendly Host" || storedFP != fpUUID {
		t.Fatalf("legacy upsert mutated UUID device: name=%q fp=%q err=%v", displayName, storedFP, err)
	}

	// Direct duplicate violates devices_owner_namespace_device_id_key.
	_, err := db.Exec(`INSERT INTO devices (owner_namespace, device_id, display_name) VALUES ('alice', 'box-1', 'box-1')`)
	assertPGErrorCode(t, err, "23505", "devices_owner_namespace_device_id_key")
}
