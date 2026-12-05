package relay

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestPGLarkApprovalUpsertListAndIsolation(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)

	// Empty list is a non-nil slice (JSON []).
	empty, err := p.ListLarkApproval("alice")
	if err != nil {
		t.Fatal(err)
	}
	assertEmptyJSONArray(t, "ListLarkApproval(empty)", empty)

	// Insert out of order across two namespaces sharing device name "alpha".
	seeds := []DeviceLarkApproval{
		{Namespace: "alice", Device: "zulu", ApprovalEnabled: true, PairingFromCard: false, NotifyEmail: "z@example.com"},
		{Namespace: "alice", Device: "alpha", ApprovalEnabled: true, PairingFromCard: true, NotifyEmail: "a@example.com"},
		{Namespace: "alice", Device: "mike", ApprovalEnabled: false, PairingFromCard: true, NotifyEmail: "m@example.com"},
		{Namespace: "bob", Device: "alpha", ApprovalEnabled: false, PairingFromCard: false, NotifyEmail: "bob@example.com"},
	}
	for _, s := range seeds {
		out, err := p.UpsertLarkApproval(s)
		if err != nil {
			t.Fatalf("UpsertLarkApproval(%s/%s): %v", s.Namespace, s.Device, err)
		}
		if out.Namespace != s.Namespace || out.Device != s.Device || out.ApprovalEnabled != s.ApprovalEnabled ||
			out.PairingFromCard != s.PairingFromCard || out.NotifyEmail != s.NotifyEmail || out.UpdatedAt.IsZero() {
			t.Fatalf("unexpected upsert return = %+v, want %+v", out, s)
		}
	}

	// ListLarkApproval is ordered by device ASC and isolated per namespace.
	aliceList, err := p.ListLarkApproval("alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(aliceList) != 3 || aliceList[0].Device != "alpha" || aliceList[1].Device != "mike" || aliceList[2].Device != "zulu" {
		t.Fatalf("aliceList order/contents = %+v", aliceList)
	}
	if !aliceList[0].ApprovalEnabled || !aliceList[0].PairingFromCard || aliceList[0].NotifyEmail != "a@example.com" {
		t.Fatalf("alice/alpha = %+v", aliceList[0])
	}

	bobList, err := p.ListLarkApproval("bob")
	if err != nil || len(bobList) != 1 || bobList[0].Device != "alpha" || bobList[0].NotifyEmail != "bob@example.com" || bobList[0].ApprovalEnabled {
		t.Fatalf("bobList = (%+v, %v)", bobList, err)
	}

	// Conflict update overwrites booleans to false (disabling), updates email, and bumps updated_at.
	backdated := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	exec(`UPDATE device_lark_approval SET updated_at = $1 WHERE namespace='alice' AND device='alpha'`, backdated)
	disabled, err := p.UpsertLarkApproval(DeviceLarkApproval{
		Namespace: "alice", Device: "alpha", ApprovalEnabled: false, PairingFromCard: false, NotifyEmail: "updated@example.com",
	})
	if err != nil {
		t.Fatalf("UpsertLarkApproval disable: %v", err)
	}
	if disabled.ApprovalEnabled || disabled.PairingFromCard || disabled.NotifyEmail != "updated@example.com" || !disabled.UpdatedAt.After(backdated) {
		t.Fatalf("updated alice/alpha = %+v", disabled)
	}
	if n := countRows(t, p, `SELECT count(*) FROM device_lark_approval WHERE namespace='alice'`); n != 3 {
		t.Fatalf("alice row count after conflict upsert = %d, want 3", n)
	}

	// Namespace is hidden in JSON output.
	raw, err := json.Marshal(disabled)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"namespace"`) {
		t.Fatalf("DeviceLarkApproval JSON leaked namespace: %s", raw)
	}

	// Direct SQL constraints: composite PK (namespace, device) and NOT NULL notify_email.
	_, err = db.Exec(`INSERT INTO device_lark_approval (namespace, device, notify_email) VALUES ('alice', 'alpha', 'dup@example.com')`)
	assertPGErrorCode(t, err, "23505", "device_lark_approval_pkey")

	_, err = db.Exec(`INSERT INTO device_lark_approval (namespace, device, notify_email) VALUES ('alice', 'null-mail', NULL)`)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23502" || pgErr.ColumnName != "notify_email" {
		t.Fatalf("NULL notify_email err = %v, want SQLSTATE 23502 on notify_email", err)
	}
}

func TestPGLarkApprovalHTTPValidationAndPersistence(t *testing.T) {
	p, _, _ := pgDeviceIDStore(t)

	const secret = "wcs_lark_admin_secret_0123456789"
	r := New(p)
	r.SetAdmin(p)
	r.SetAdminSecret(secret)

	// Missing required fields are rejected with 400 and write nothing to Postgres.
	for _, body := range []string{
		`{"device":"box","notify_email":"a@example.com"}`,
		`{"namespace":"alice","notify_email":"a@example.com"}`,
		`{"namespace":"alice","device":"box"}`,
		`{"namespace":"alice","device":"box","notify_email":""}`,
	} {
		rr := larkAdminRequest(t, r, http.MethodPost, "/admin/devices/lark", body, secret)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("POST %s status = %d, want 400 (body=%s)", body, rr.Code, rr.Body.String())
		}
	}
	if rr := larkAdminRequest(t, r, http.MethodGet, "/admin/devices/lark", "", secret); rr.Code != http.StatusBadRequest {
		t.Fatalf("GET without namespace status = %d, want 400", rr.Code)
	}
	if n := countRows(t, p, `SELECT count(*) FROM device_lark_approval`); n != 0 {
		t.Fatalf("rejected HTTP requests persisted %d rows", n)
	}

	// Empty namespace GET yields JSON {"devices":[]}.
	emptyRR := larkAdminRequest(t, r, http.MethodGet, "/admin/devices/lark?namespace=alice", "", secret)
	if emptyRR.Code != http.StatusOK || !strings.Contains(emptyRR.Body.String(), `"devices":[]`) {
		t.Fatalf("empty GET = %d %s", emptyRR.Code, emptyRR.Body.String())
	}

	// Create then disable via POST and verify GET reads real Postgres state without leaking namespace.
	rr := larkAdminRequest(t, r, http.MethodPost, "/admin/devices/lark",
		`{"namespace":"alice","device":"workstation","approval_enabled":true,"pairing_from_card":true,"notify_email":"alice@example.com"}`, secret)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST create = %d %s", rr.Code, rr.Body.String())
	}
	rr = larkAdminRequest(t, r, http.MethodPost, "/admin/devices/lark",
		`{"namespace":"alice","device":"workstation","approval_enabled":false,"pairing_from_card":false,"notify_email":"ops@example.com"}`, secret)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST disable = %d %s", rr.Code, rr.Body.String())
	}
	getRR := larkAdminRequest(t, r, http.MethodGet, "/admin/devices/lark?namespace=alice", "", secret)
	if getRR.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", getRR.Code, getRR.Body.String())
	}
	if strings.Contains(getRR.Body.String(), `"namespace"`) {
		t.Fatalf("GET leaked namespace: %s", getRR.Body.String())
	}
	var out struct {
		Devices []DeviceLarkApproval `json:"devices"`
	}
	if err := json.Unmarshal(getRR.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Devices) != 1 || out.Devices[0].Device != "workstation" ||
		out.Devices[0].ApprovalEnabled || out.Devices[0].PairingFromCard ||
		out.Devices[0].NotifyEmail != "ops@example.com" {
		t.Fatalf("GET devices = %+v", out.Devices)
	}
}
