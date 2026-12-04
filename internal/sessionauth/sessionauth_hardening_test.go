package sessionauth

import (
	"encoding/json"
	"math/rand/v2"
	"testing"
	"time"
)

func TestOpenValidForMatrix(t *testing.T) {
	future := time.Now().Add(time.Hour)
	past := time.Now().Add(-time.Second)

	ownerBase := Open{
		Session:         "sess-1",
		CallerNamespace: "alice",
		OwnerNamespace:  "alice",
		Device:          "box-1",
		Capabilities:    FullCapabilities,
	}
	if !ownerBase.ValidFor("box-1") {
		t.Fatal("valid owner Open rejected")
	}

	delegatedBase := Open{
		Session:               "sess-2",
		CallerNamespace:       "bob",
		OwnerNamespace:        "alice",
		Device:                "box-1",
		Capabilities:          UseCapabilities,
		GrantID:               "grant-1",
		CredentialID:          "cred-1",
		ControllerFingerprint: "SHA256:ctrl-bob",
		ExpiresAt:             future,
	}
	if !delegatedBase.ValidFor("box-1") {
		t.Fatal("valid delegated Open rejected")
	}

	scopedBase := Open{
		Session:         "sess-3",
		CallerNamespace: "alice",
		OwnerNamespace:  "alice",
		Device:          "box-1",
		Capabilities:    Exec,
		GrantID:         "scoped-1",
		CredentialID:    "cred-2",
		ExpiresAt:       future,
		ExecOnly:        "systemctl restart app",
	}
	if !scopedBase.ValidFor("box-1") {
		t.Fatal("valid scoped Open rejected")
	}

	cases := []struct {
		name   string
		base   Open
		mutate func(*Open)
		device string
		want   bool
	}{
		// Owner session validation
		{"owner_use_caps", ownerBase, func(o *Open) { o.Capabilities = UseCapabilities }, "box-1", true},
		{"owner_empty_session", ownerBase, func(o *Open) { o.Session = "" }, "box-1", false},
		{"owner_empty_caller_ns", ownerBase, func(o *Open) { o.CallerNamespace = "" }, "box-1", false},
		{"owner_empty_owner_ns", ownerBase, func(o *Open) { o.OwnerNamespace = "" }, "box-1", false},
		{"owner_wrong_device", ownerBase, func(o *Open) {}, "box-2", false},
		{"owner_zero_caps", ownerBase, func(o *Open) { o.Capabilities = 0 }, "box-1", false},
		{"owner_invalid_cap_bit5", ownerBase, func(o *Open) { o.Capabilities = 1 << 5 }, "box-1", false},
		{"owner_invalid_cap_bit7", ownerBase, func(o *Open) { o.Capabilities = 1 << 7 }, "box-1", false},
		{"owner_full_plus_invalid_bit", ownerBase, func(o *Open) { o.Capabilities = FullCapabilities | (1 << 7) }, "box-1", false},

		// Delegated non-scoped session validation: UseCapabilities only, NEVER Console
		{"delegated_console_escalation_full", delegatedBase, func(o *Open) { o.Capabilities = FullCapabilities }, "box-1", false},
		{"delegated_console_only", delegatedBase, func(o *Open) { o.Capabilities = Console }, "box-1", false},
		{"delegated_exec_plus_console", delegatedBase, func(o *Open) { o.Capabilities = Exec | Console }, "box-1", false},
		{"delegated_partial_exec_only_caps", delegatedBase, func(o *Open) { o.Capabilities = Exec }, "box-1", false},
		{"delegated_partial_read_write", delegatedBase, func(o *Open) { o.Capabilities = Read | Write }, "box-1", false},
		{"delegated_missing_controller_fp", delegatedBase, func(o *Open) { o.ControllerFingerprint = "" }, "box-1", false},
		{"delegated_missing_credential_id", delegatedBase, func(o *Open) { o.CredentialID = "" }, "box-1", false},
		{"delegated_zero_expiry", delegatedBase, func(o *Open) { o.ExpiresAt = time.Time{} }, "box-1", false},
		{"delegated_expired", delegatedBase, func(o *Open) { o.ExpiresAt = past }, "box-1", false},
		{"delegated_empty_session", delegatedBase, func(o *Open) { o.Session = "" }, "box-1", false},
		{"delegated_empty_caller_ns", delegatedBase, func(o *Open) { o.CallerNamespace = "" }, "box-1", false},
		{"delegated_empty_owner_ns", delegatedBase, func(o *Open) { o.OwnerNamespace = "" }, "box-1", false},
		{"delegated_wrong_device", delegatedBase, func(o *Open) {}, "other-box", false},

		// Scoped command session validation: Exec only, NEVER Console or UseCapabilities
		{"scoped_console_escalation", scopedBase, func(o *Open) { o.Capabilities = Exec | Console }, "box-1", false},
		{"scoped_full_caps", scopedBase, func(o *Open) { o.Capabilities = FullCapabilities }, "box-1", false},
		{"scoped_use_caps", scopedBase, func(o *Open) { o.Capabilities = UseCapabilities }, "box-1", false},
		{"scoped_exec_read", scopedBase, func(o *Open) { o.Capabilities = Exec | Read }, "box-1", false},
		{"scoped_missing_grant_id", scopedBase, func(o *Open) { o.GrantID = "" }, "box-1", false},
		{"scoped_missing_credential_id", scopedBase, func(o *Open) { o.CredentialID = "" }, "box-1", false},
		{"scoped_zero_expiry", scopedBase, func(o *Open) { o.ExpiresAt = time.Time{} }, "box-1", false},
		{"scoped_expired", scopedBase, func(o *Open) { o.ExpiresAt = past }, "box-1", false},
		{"scoped_empty_session", scopedBase, func(o *Open) { o.Session = "" }, "box-1", false},
		{"scoped_empty_caller_ns", scopedBase, func(o *Open) { o.CallerNamespace = "" }, "box-1", false},
		{"scoped_empty_owner_ns", scopedBase, func(o *Open) { o.OwnerNamespace = "" }, "box-1", false},
		{"scoped_wrong_device", scopedBase, func(o *Open) {}, "other-box", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := tc.base
			tc.mutate(&o)
			if got := o.ValidFor(tc.device); got != tc.want {
				t.Errorf("ValidFor(%q) = %v, want %v (open=%+v)", tc.device, got, tc.want, o)
			}
		})
	}
}

func TestOpenControllerOKContract(t *testing.T) {
	cases := []struct {
		name string
		open Open
		fp   string
		want bool
	}{
		{
			name: "bound_grant_exact_match",
			open: Open{ControllerFingerprint: "SHA256:ctrl-a"},
			fp:   "SHA256:ctrl-a",
			want: true,
		},
		{
			name: "bound_grant_mismatch",
			open: Open{ControllerFingerprint: "SHA256:ctrl-a"},
			fp:   "SHA256:ctrl-b",
			want: false,
		},
		{
			name: "bound_grant_empty_handshake_fp",
			open: Open{ControllerFingerprint: "SHA256:ctrl-a"},
			fp:   "",
			want: false,
		},
		{
			name: "scoped_token_allows_paired_controller",
			open: Open{ExecOnly: "systemctl restart app"},
			fp:   "SHA256:any-paired-controller",
			want: true,
		},
		{
			name: "empty_exec_only_and_empty_grant_fp_rejects_nonempty_fp",
			open: Open{},
			fp:   "SHA256:ctrl-a",
			want: false,
		},
		{
			// Fail-closed contract: when ExecOnly is empty, a grant with no
			// ControllerFingerprint names NO controller and must NEVER match an
			// empty fingerprint via "" == "".
			name: "empty_exec_only_and_empty_grant_fp_must_reject_empty_fp",
			open: Open{},
			fp:   "",
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.open.ControllerOK(tc.fp); got != tc.want {
				t.Errorf("Open{ExecOnly:%q, ControllerFingerprint:%q}.ControllerOK(%q) = %v, want %v",
					tc.open.ExecOnly, tc.open.ControllerFingerprint, tc.fp, got, tc.want)
			}
		})
	}
}

func TestCapabilitiesBitmasksAndJSONRoundTrip(t *testing.T) {
	// Every non-zero combination of the 5 defined capability bits must be valid and round-trip.
	for raw := uint8(1); raw <= uint8(FullCapabilities); raw++ {
		c := Capabilities(raw)
		if !c.Valid() {
			t.Fatalf("Capabilities(%#x).Valid() = false, want true", raw)
		}
		b, err := json.Marshal(c)
		if err != nil {
			t.Fatalf("Marshal(%#x): %v", raw, err)
		}
		var got Capabilities
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatalf("Unmarshal(%s): %v", b, err)
		}
		if got != c {
			t.Fatalf("round-trip %#x -> %s -> %#x", raw, b, got)
		}
	}

	// Zero and out-of-range bitmasks must be invalid and refuse JSON marshaling.
	invalidCaps := []Capabilities{0, 1 << 5, 1 << 6, 1 << 7, FullCapabilities | (1 << 5), FullCapabilities | (1 << 7), 0xff}
	for _, c := range invalidCaps {
		if c.Valid() {
			t.Errorf("Capabilities(%#x).Valid() = true, want false", uint8(c))
		}
		if b, err := json.Marshal(c); err == nil {
			t.Errorf("Marshal(Capabilities(%#x)) succeeded with %s, want error", uint8(c), b)
		}
	}

	// Non-string and malformed wire encodings must fail UnmarshalJSON.
	badJSON := []string{`""`, `"   "`, `"exec,exec"`, `"exec,admin"`, `123`, `null`, `true`, `["exec"]`, `{}`}
	for _, raw := range badJSON {
		var c Capabilities
		if err := json.Unmarshal([]byte(raw), &c); err == nil {
			t.Errorf("UnmarshalJSON(%s) succeeded with %v, want error", raw, c)
		}
	}

	// Has semantics check.
	if UseCapabilities.Has(Console) {
		t.Fatal("UseCapabilities must not include Console")
	}
	if !FullCapabilities.Has(UseCapabilities) || !FullCapabilities.Has(Console) {
		t.Fatal("FullCapabilities must include UseCapabilities and Console")
	}
	if (Exec | Read).Has(Exec | Write) {
		t.Fatal("(Exec|Read).Has(Exec|Write) must be false")
	}

	// Full Open struct JSON round-trip for delegated and scoped sessions.
	exp := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
	samples := []Open{
		{
			Op: "open", Session: "s1", CallerNamespace: "alice", OwnerNamespace: "alice",
			Device: "dev1", Capabilities: FullCapabilities,
		},
		{
			Op: "open", Session: "s2", CallerNamespace: "bob", OwnerNamespace: "alice",
			Device: "dev1", Capabilities: UseCapabilities, GrantID: "g1", CredentialID: "c1",
			ControllerFingerprint: "SHA256:ctrl-bob", ExpiresAt: exp,
		},
		{
			Op: "open", Session: "s3", CallerNamespace: "alice", OwnerNamespace: "alice",
			Device: "dev1", Capabilities: Exec, GrantID: "sc1", CredentialID: "c2",
			ExpiresAt: exp, ExecOnly: "systemctl restart app",
		},
	}
	for i, want := range samples {
		data, err := json.Marshal(want)
		if err != nil {
			t.Fatalf("sample %d marshal: %v", i, err)
		}
		var got Open
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatalf("sample %d unmarshal: %v", i, err)
		}
		if got != want {
			t.Fatalf("sample %d round-trip:\n  got:  %+v\n  want: %+v", i, got, want)
		}
	}
}

func TestPBT_NoCapabilityEscalationOrExecOnlyWidening(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261205, 81))
	now := time.Now()
	expiries := []time.Time{
		{},
		now.Add(-time.Hour),
		now.Add(-time.Millisecond),
		now.Add(time.Minute),
		now.Add(24 * time.Hour),
	}
	sessions := []string{"", "s-1", "s-2"}
	namespaces := []string{"", "alice", "bob"}
	devices := []string{"", "dev-1", "dev-2"}
	grants := []string{"", "grant-1", "sc-1"}
	creds := []string{"", "cred-1"}
	fps := []string{"", "SHA256:ctrl-1", "SHA256:ctrl-2"}
	execOnlys := []string{"", "systemctl restart app", "id"}

	for i := 0; i < 2000; i++ {
		o := Open{
			Session:               sessions[rng.IntN(len(sessions))],
			CallerNamespace:       namespaces[rng.IntN(len(namespaces))],
			OwnerNamespace:        namespaces[rng.IntN(len(namespaces))],
			Device:                devices[rng.IntN(len(devices))],
			Capabilities:          Capabilities(uint8(rng.IntN(256))),
			GrantID:               grants[rng.IntN(len(grants))],
			CredentialID:          creds[rng.IntN(len(creds))],
			ControllerFingerprint: fps[rng.IntN(len(fps))],
			ExpiresAt:             expiries[rng.IntN(len(expiries))],
			ExecOnly:              execOnlys[rng.IntN(len(execOnlys))],
		}

		targetDev := "dev-1"
		valid := o.ValidFor(targetDev)

		// Invariant 1: non-scoped Open with empty ControllerFingerprint must fail closed in ControllerOK.
		if o.ExecOnly == "" && o.ControllerFingerprint == "" {
			if o.ControllerOK("") || o.ControllerOK("SHA256:ctrl-1") {
				t.Fatalf("case %d: empty ControllerFingerprint passed ControllerOK: %+v", i, o)
			}
		}

		if !valid {
			continue
		}

		// Invariant 2: valid Open must always carry valid Capabilities and exact device match.
		if !o.Capabilities.Valid() || o.Device != targetDev {
			t.Fatalf("case %d: ValidFor accepted invalid capabilities or wrong device: %+v", i, o)
		}

		// Invariant 3: delegated or scoped session MUST NEVER hold Console.
		if (o.GrantID != "" || o.ExecOnly != "") && o.Capabilities.Has(Console) {
			t.Fatalf("case %d: PRIVILEGE ESCALATION — delegated/scoped Open granted Console: %+v", i, o)
		}

		// Invariant 4: scoped session MUST NEVER widen beyond Exec.
		if o.ExecOnly != "" {
			if o.Capabilities != Exec {
				t.Fatalf("case %d: SCOPED WIDENING — ExecOnly session granted caps %s (%#x): %+v", i, o.Capabilities, uint8(o.Capabilities), o)
			}
			if o.GrantID == "" || o.CredentialID == "" || o.ExpiresAt.IsZero() {
				t.Fatalf("case %d: ExecOnly session missing grant metadata: %+v", i, o)
			}
		}

		// Invariant 5: delegated non-scoped session MUST carry exact UseCapabilities and a bound controller fingerprint.
		if o.GrantID != "" && o.ExecOnly == "" {
			if o.Capabilities != UseCapabilities {
				t.Fatalf("case %d: delegated non-scoped session caps = %s, want UseCapabilities", i, o.Capabilities)
			}
			if o.ControllerFingerprint == "" {
				t.Fatalf("case %d: delegated non-scoped session missing ControllerFingerprint", i)
			}
			if !o.ControllerOK(o.ControllerFingerprint) {
				t.Fatalf("case %d: ControllerOK rejected matching fingerprint", i)
			}
			if o.ControllerOK("") || o.ControllerOK(o.ControllerFingerprint+"-other") {
				t.Fatalf("case %d: ControllerOK accepted mismatched fingerprint", i)
			}
		}

		// Invariant 6: JSON round-trip never widens Capabilities or strips ExecOnly.
		wire, err := json.Marshal(o)
		if err != nil {
			t.Fatalf("case %d: marshal valid Open failed: %v", i, err)
		}
		var roundTripped Open
		if err := json.Unmarshal(wire, &roundTripped); err != nil {
			t.Fatalf("case %d: unmarshal valid Open failed: %v", i, err)
		}
		if roundTripped.Capabilities != o.Capabilities || roundTripped.ExecOnly != o.ExecOnly || roundTripped.GrantID != o.GrantID {
			t.Fatalf("case %d: JSON round-trip altered auth fields: %+v -> %+v", i, o, roundTripped)
		}
	}
}
