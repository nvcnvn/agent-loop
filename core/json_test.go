package core_test

import (
	"encoding/json/v2"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
)

type waits struct {
	Wait  time.Duration            `json:"wait"`
	Maybe *time.Duration           `json:"maybe"`
	Each  map[string]time.Duration `json:"each"`
	Limit core.Limits              `json:"limit"`
	N     int                      `json:"n"`
}

func TestDecodeJSONReadsDurationsAsTextOrNanoseconds(t *testing.T) {
	var got waits
	err := core.DecodeJSON(strings.NewReader(`{"wait":"1m30s","maybe":"250ms","each":{"a":"2h","b":5},"limit":{"max_runtime":"15m"},"n":3}`), &got)
	if err != nil || got.Wait != 90*time.Second || *got.Maybe != 250*time.Millisecond || got.Each["a"] != 2*time.Hour || got.Each["b"] != 5 ||
		got.Limit.MaxRuntime != 15*time.Minute || got.N != 3 {
		t.Fatalf("%+v %v", got, err)
	}
	got = waits{Wait: 7}
	if err := core.DecodeJSON(strings.NewReader(`{"wait":null,"maybe":null,"limit":{"max_runtime":60000000000}}`), &got); err != nil ||
		got.Wait != 7 || got.Maybe != nil || got.Limit.MaxRuntime != time.Minute {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestDecodeJSONRefusesWhatItCannotRead(t *testing.T) {
	for in, want := range map[string]string{
		`{"wait":"soon"}`: `invalid duration "soon"`, `{"wait":"30"}`: `missing unit`, `{"wait":1.5}`: "1.5", `{"wait":{}}`: "wait",
		`{"n":"3"}`: "n", `{"each":{"a":"10x"}}`: "/each/a", `{"n":1`: "unexpected end",
	} {
		if err := core.DecodeJSON(strings.NewReader(in), &waits{}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", in, err, want)
		}
	}
	if err := core.DecodeJSON(strings.NewReader(""), &waits{}); !errors.Is(err, io.EOF) {
		t.Errorf("empty: %v", err)
	}
	if err := core.DecodeJSON(strings.NewReader(`{"typo":1}`), &waits{}); err != nil {
		t.Errorf("unknown field: %v", err)
	}
	if err := core.DecodeJSON(strings.NewReader(`{"typo":1}`), &waits{}, json.RejectUnknownMembers(true)); err == nil || !strings.Contains(err.Error(), "typo") {
		t.Errorf("unknown field: %v", err)
	}
}

func FuzzDecodeJSON(f *testing.F) {
	for _, seed := range []string{`{"wait":"1h"}`, `{"wait":"-1ns","each":{"":"x"}}`, `{"maybe":1e30}`, `[]`, "\"\x00"} {
		f.Add(seed)
	}
	f.Fuzz(func(_ *testing.T, in string) { _ = core.DecodeJSON(strings.NewReader(in), &waits{}) })
}
