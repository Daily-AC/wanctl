package contact

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestValidateAddressAndIdentity(t *testing.T) {
	if got, err := ValidateAddress("  alice@example.com "); err != nil || got != "alice@example.com" {
		t.Fatalf("valid email failed: %q %v", got, err)
	}
	for _, bad := range []string{"", "a\r\nb@example.com", "Alice <a@example.com>", "a@localhost", "123+u@users.noreply.github.com"} {
		if _, err := ValidateAddress(bad); !errors.Is(err, ErrEmailInvalid) {
			t.Errorf("ValidateAddress(%q) = %v, want ErrEmailInvalid", bad, err)
		}
	}
	if p, s, ok := IdentityParams(" GitHub ", " 42 "); !ok || p != "github" || s != "42" {
		t.Fatalf("IdentityParams = %q %q %v", p, s, ok)
	}
	now := time.Now()
	if (Email{Address: "a@b.c"}).Confirmed() != "" || (Email{Address: "a@b.c", ConfirmedAt: &now}).Confirmed() != "a@b.c" {
		t.Fatal("Confirmed() mismatch")
	}
}

func TestWriteErrorMappings(t *testing.T) {
	disabled := errors.New("account-disabled")
	h := &Handler{ErrDisabled: disabled}
	cases := []struct {
		err  error
		code int
	}{
		{&RateError{Kind: ErrEmailRateAddress, RetryAt: time.Now().Add(time.Minute)}, http.StatusTooManyRequests},
		{disabled, http.StatusForbidden},
		{ErrEmailInvalid, http.StatusBadRequest},
		{ErrEmailUnchanged, http.StatusConflict},
		{ErrTokenUnknown, http.StatusNotFound},
		{ErrTokenUsed, http.StatusGone},
		{ErrTokenExpired, http.StatusGone},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		h.writeError(rec, tc.err)
		if rec.Code != tc.code || strings.TrimSpace(rec.Body.String()) != tc.err.Error() {
			t.Errorf("err %v -> %d %q, want %d", tc.err, rec.Code, rec.Body.String(), tc.code)
		}
	}
}
