package core

import (
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"time"
)

var durations = json.UnmarshalFromFunc(func(dec *jsontext.Decoder, d *time.Duration) error {
	if dec.PeekKind() != '"' {
		return errors.ErrUnsupported // read it as a number
	}
	var text string
	if err := json.UnmarshalDecode(dec, &text); err != nil {
		return err
	}
	parsed, err := time.ParseDuration(text)
	if err != nil {
		return fmt.Errorf("%s: %w", dec.StackPointer(), err)
	}
	*d = parsed
	return nil
})

// DecodeJSON reads one value from r as encoding/json does, and also takes text such as "1m30s" for a time.Duration.
func DecodeJSON(r io.Reader, v any, opts ...json.Options) error {
	opts = append([]json.Options{jsonv1.DefaultOptionsV1(), json.WithUnmarshalers(durations)}, opts...)
	return json.UnmarshalDecode(jsontext.NewDecoder(r, opts...), v, opts...)
}
