package bus_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"birdie/internal/bus"
)

type unreadableLead struct{ bus.Store }

func (s unreadableLead) GetState(ctx context.Context, key string) (string, error) {
	if key == bus.LeadKey {
		return "", errors.New("test read failure")
	}
	return s.Store.GetState(ctx, key)
}

func TestABrokenLeadSettingLeavesMailOrdinaryAndWarnsOnce(t *testing.T) {
	for _, tc := range []struct {
		name, raw, warning string
	}{
		{name: "missing"},
		{name: "empty", raw: " "},
		{name: "bad JSON", raw: "{", warning: "invalid lead setting"},
		{name: "system name", raw: `{"agent":"birdie","since":"2026-12-29","keeps":["releases"]}`, warning: "invalid lead setting"},
		{name: "bad date", raw: `{"agent":"eva","since":"2026-02-30","keeps":["releases"]}`, warning: "invalid lead setting date"},
		{name: "bad keeps", raw: `{"agent":"eva","since":"2026-12-29","keeps":[null]}`, warning: "lead keeps must contain nonempty phrases"},
		{name: "unreadable", warning: "could not read lead setting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, st := newBus(t)
			ctx := t.Context()
			addAgent(t, st, "eva", nil)
			addAgent(t, st, "bob", nil)
			var source bus.Store = st
			if tc.raw != "" {
				if err := st.SetState(ctx, bus.LeadKey, tc.raw); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "unreadable" {
				source = unreadableLead{st}
			}
			var logs bytes.Buffer
			b := bus.New(source, slog.New(slog.NewTextHandler(&logs, nil)))
			for range 2 {
				if _, err := b.Send(ctx, "eva", bus.SendInput{To: "bob", Content: "do 14 before 9"}); err != nil {
					t.Fatal(err)
				}
				mail, err := b.Receive(ctx, "bob", "", 0)
				if err != nil || len(mail) != 1 || mail[0].Lead != nil {
					t.Fatalf("mail = %+v, %v", mail, err)
				}
			}
			if tc.warning == "" {
				if logs.Len() != 0 {
					t.Fatalf("logs = %s", &logs)
				}
			} else if strings.Count(logs.String(), "level=WARN") != 1 || !strings.Contains(logs.String(), tc.warning) {
				t.Fatalf("logs = %s, want one warning about %q", &logs, tc.warning)
			}
		})
	}
}
