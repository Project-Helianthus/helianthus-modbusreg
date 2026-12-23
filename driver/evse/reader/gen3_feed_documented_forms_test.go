package reader

import (
	"context"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
)

func TestDocumentedReadbackKeepsInstallationCurrentFromSettings(t *testing.T) {
	for _, firmware := range []string{"26.34.0", "26.42.0"} {
		t.Run(firmware, func(t *testing.T) {
			cfg := mutationConfig()
			cfg.Version, cfg.PersistentSettingsQualified = firmware, true
			r, _, c, clk := runWith(t, cfg, syntheticPublication(), nil)
			waitFor(t, "the first poll", func() bool {
				p, _ := r.Payload(SlotCommonSystemInfo)
				return p.Present
			})
			ctx := context.Background()
			poll := func(wall int64, s scalars) {
				t.Helper()
				clk.set(time.Unix(wall, 0))
				c.endpoint.push(step{echo: true, terminal: terminal(6, 28, readbackBody(s)), wall: wall})
				rec, err := r.Acquisition().Acquire(ctx, tesla.FC100OperationWCGetProvisional)
				if err != nil || rec.State != tesla.Gen3ReadEvidenceAck {
					t.Fatalf("poll: %s, %v", rec.State, err)
				}
				if err := r.IngestPolled(ctx, rec); err != nil {
					t.Fatal(err)
				}
				last, ok := r.Feed().LastProvisional()
				if !ok || !last.Readback.HasConfiguredCurrent || last.Readback.ConfiguredCurrentAmps != 32 || last.Readback.HasInhibit != (s.inhibit != nil) {
					t.Fatalf("the native t28 fields were changed: %+v", last)
				}
			}

			poll(990, scalars{limit: u(32), configured: u(32)})
			wantNone(t, r.View(), ElementConfiguredCurrent)
			wantNone(t, r.View(), ElementAllocatedCurrent)

			c.endpoint.push(step{terminal: installation(32), wall: 1000},
				step{terminal: terminal(6, 8, []byte{0x0a, 0x02, 0x08, 0x10}), wall: 1000})
			settings, err := r.Acquisition().ConfigurePersistentCurrent(ctx, tesla.PersistentSettingsRequest{
				MaxOutputCurrentAmps: 16, OperationIdentity: "settings", Deadline: time.Now().Add(5 * time.Second),
			})
			if err != nil || !settings.HasReturnedCurrent || settings.ReturnedMaxOutputCurrentAmps != 16 {
				t.Fatalf("settings: %+v, %v", settings, err)
			}
			if err := r.IngestPersistent(ctx, settings); err != nil {
				t.Fatal(err)
			}
			poll(1002, scalars{limit: u(12), timeout: u(899), configured: u(32)})
			view := r.View()
			wantAmps(t, view, ElementConfiguredCurrent, 16)
			wantAmps(t, view, ElementAllocatedCurrent, 12)
			wantNone(t, view, ElementSupply)
			configured, _ := view.Fact(ElementConfiguredCurrent)
			if configured.Receipt != receiptOf(settings.Receipt) {
				t.Fatalf("configured current has receipt %+v", configured.Receipt)
			}

			poll(1003, scalars{limit: u(32), inhibit: b(true), configured: u(32)})
			view = r.View()
			wantAmps(t, view, ElementAllocatedCurrent, 0)
			if supply, ok := view.Fact(ElementSupply); !ok || supply.Symbol != SymbolSupplyDisabled {
				t.Fatalf("inhibit-true view %+v", view)
			}
		})
	}
}

func TestFeedDocumentedOmissionRemainsUnknownUntilThePauseEnds(t *testing.T) {
	for _, clearBySet := range []bool{false, true} {
		f := NewFeed()
		f.documented = true
		f.acknowledgedSet(rcpt(1, time.Second), tesla.ProvisionalCurrentLimitRequest{
			LimitCurrentMaxAmps: 6, LimitTimeoutSeconds: 900, InhibitCharging: true,
		})
		omitted := scalars{limit: u(6), timeout: u(60)}
		if f.Provisional(standalone(2, 900*time.Second, omitted)) || len(f.View(at(900*time.Second)).Facts) != 0 {
			t.Fatal("omission supplied facts during the pause")
		}
		next := 901 * time.Second
		if clearBySet {
			f.acknowledgedSet(rcpt(3, 900*time.Second+time.Millisecond), tesla.ProvisionalCurrentLimitRequest{
				LimitCurrentMaxAmps: 12, LimitTimeoutSeconds: 900,
			})
			next -= 500 * time.Millisecond
		}
		f.Provisional(standalone(4, next, scalars{limit: u(12), timeout: u(60)}))
		wantAmps(t, f.View(at(next)), ElementAllocatedCurrent, 12)
	}
}
