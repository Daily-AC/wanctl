package httpconn

import (
	"encoding/json"
	"errors"
	"io"
)

// DecodeControl reads exactly one bounded /h/poll or /h/dial response.
// Reading to EOF also catches a truncated HTTP body after a valid JSON prefix.
// Callers must discard dst on error, even if some fields were decoded.
func DecodeControl(r io.Reader, maxBytes int64, dst any) error {
	body, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return err
	}
	if int64(len(body)) > maxBytes {
		return errors.New("relay control response too large")
	}
	if err := json.Unmarshal(body, dst); err != nil {
		// Custom unmarshallers can include sensitive field values in the error.
		return errors.New("invalid relay control response")
	}
	return nil
}
