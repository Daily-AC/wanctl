package delegation

import (
	"math/rand/v2"
	"testing"
	"time"
)

func TestDeviceTargetAndScopedTokenPrefix(t *testing.T) {
	cases := []struct {
		dev  Device
		want string
	}{
		{Device{Namespace: "alice", ID: "box-1"}, "alice/box-1"},
		{Device{Namespace: "ns", ID: "dev"}, "ns/dev"},
		{Device{Namespace: "team_a", ID: "gpu.01"}, "team_a/gpu.01"},
	}
	for _, tc := range cases {
		if got := tc.dev.Target(); got != tc.want {
			t.Errorf("%+v.Target() = %q, want %q", tc.dev, got, tc.want)
		}
	}
	if ScopedTokenPrefix != "wcs_" {
		t.Fatalf("ScopedTokenPrefix = %q, want wcs_", ScopedTokenPrefix)
	}
}

func TestAccessAllowsContract(t *testing.T) {
	future := time.Now().Add(time.Hour)
	past := time.Now().Add(-time.Second)

	t.Run("non_delegated_allows_any_target", func(t *testing.T) {
		a := Access{Namespace: "alice", Delegated: false}
		for _, target := range []string{"alice/box", "bob/other", ""} {
			if !a.Allows(target) {
				t.Errorf("non-delegated Access.Allows(%q) = false, want true", target)
			}
		}
	})

	t.Run("delegated_exact_match_and_prefix_collision_rejection", func(t *testing.T) {
		a := Access{
			Namespace: "ns",
			Delegated: true,
			GrantID:   "g1",
			ExpiresAt: future,
			Devices: []Device{
				{Namespace: "ns", ID: "dev", Fingerprint: "SHA256:fp1"},
				{Namespace: "ns", ID: "prod-1", Fingerprint: "SHA256:fp2"},
			},
		}

		for _, allowed := range []string{"ns/dev", "ns/prod-1"} {
			if !a.Allows(allowed) {
				t.Errorf("Allows(%q) = false, want true", allowed)
			}
		}
		for _, denied := range []string{
			"ns/dev2",
			"ns/dev-1",
			"ns/de",
			"ns2/dev",
			"ns/dev/extra",
			"ns/prod-10",
			"NS/dev",
			"dev",
			"",
		} {
			if a.Allows(denied) {
				t.Errorf("Allows(%q) = true, want false (prefix/case/unlisted collision)", denied)
			}
		}
	})

	t.Run("delegated_expired_zero_expiry_and_empty_devices_fail_closed", func(t *testing.T) {
		cases := []struct {
			name   string
			access Access
		}{
			{
				name: "expired_grant",
				access: Access{
					Delegated: true,
					ExpiresAt: past,
					Devices:   []Device{{Namespace: "ns", ID: "dev"}},
				},
			},
			{
				name: "zero_expires_at",
				access: Access{
					Delegated: true,
					ExpiresAt: time.Time{},
					Devices:   []Device{{Namespace: "ns", ID: "dev"}},
				},
			},
			{
				name: "nil_devices",
				access: Access{
					Delegated: true,
					ExpiresAt: future,
					Devices:   nil,
				},
			},
			{
				name: "empty_devices",
				access: Access{
					Delegated: true,
					ExpiresAt: future,
					Devices:   []Device{},
				},
			},
			{
				name: "expired_scoped_token",
				access: Access{
					Delegated: true,
					ExpiresAt: past,
					ExecOnly:  "systemctl restart app",
					Devices:   []Device{{Namespace: "ns", ID: "dev"}},
				},
			},
		}
		for _, tc := range cases {
			if tc.access.Allows("ns/dev") {
				t.Errorf("%s: Allows(\"ns/dev\") = true, want false", tc.name)
			}
		}
	})

	t.Run("scoped_delegated_access_allows_only_pinned_device", func(t *testing.T) {
		a := Access{
			Namespace: "ns",
			Delegated: true,
			ExpiresAt: future,
			ExecOnly:  "systemctl restart app",
			Devices:   []Device{{Namespace: "ns", ID: "dev"}},
		}
		if !a.Allows("ns/dev") {
			t.Fatal("active scoped access rejected its pinned device")
		}
		if a.Allows("ns/dev2") || a.Allows("ns/other") {
			t.Fatal("active scoped access allowed an unpinned device")
		}
	})
}

func TestPBT_DelegationAccessAllowsStrictMembership(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261205, 91))
	now := time.Now()
	namespaces := []string{"ns", "ns2", "n"}
	deviceIDs := []string{"dev", "dev2", "de", "dev-1", "dev_a"}

	var universe []Device
	for _, ns := range namespaces {
		for _, id := range deviceIDs {
			universe = append(universe, Device{Namespace: ns, ID: id})
		}
	}

	expiries := []struct {
		t      time.Time
		active bool
	}{
		{time.Time{}, false},
		{now.Add(-time.Hour), false},
		{now.Add(-time.Second), false},
		{now.Add(time.Hour), true},
		{now.Add(24 * time.Hour), true},
	}

	for i := 0; i < 1000; i++ {
		exp := expiries[rng.IntN(len(expiries))]
		k := rng.IntN(5) // 0..4 devices
		var devs []Device
		allowedSet := make(map[string]bool, k)
		for j := 0; j < k; j++ {
			d := universe[rng.IntN(len(universe))]
			devs = append(devs, d)
			allowedSet[d.Target()] = true
		}
		a := Access{
			Namespace: "ns",
			Delegated: true,
			ExpiresAt: exp.t,
			Devices:   devs,
		}
		if rng.IntN(2) == 0 {
			a.ExecOnly = "echo scoped"
		}

		for _, cand := range universe {
			target := cand.Target()
			want := exp.active && allowedSet[target]
			if got := a.Allows(target); got != want {
				t.Fatalf("case %d: Allows(%q) = %v, want %v (active=%v devices=%v)", i, target, got, want, exp.active, devs)
			}
		}
	}
}
