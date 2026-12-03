package driver

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"testing"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"golang.org/x/sys/unix"
)

type growattRecordedRTUExchange struct {
	Name     string
	Request  string `json:"request_hex"`
	Response string `json:"response_hex"`
}

func TestGrowattRecordedSession(t *testing.T) {
	data, err := os.ReadFile("replay/testdata/rs485-storage.json")
	if err != nil {
		t.Fatal(err)
	}
	var source struct {
		Config struct {
			UnitID                                           byte
			Baud                                             uint32
			StopBits                                         uint8
			ResponseTimeout, MaxResponseDelay, MaxQuiescence time.Duration
		}
		Exchanges       []growattRecordedRTUExchange
		Quantities      map[string]map[semreg.DefinitionID]semreg.Quantity
		OperatingStatus map[string]*semreg.Symbol `json:"operating_status"`
		ChargeDirection map[string]*semreg.Symbol `json:"charge_direction"`
	}
	if err := json.Unmarshal(data, &source); err != nil {
		t.Fatal(err)
	}

	peer, serialPath := openGrowattReplayPTY(t)
	serialConfig := source.Config
	cfg := growattTestConfig()
	cfg.Transport, err = json.Marshal(map[string]any{
		"serial_path": serialPath, "parity": "none", "baud": serialConfig.Baud, "stop_bits": serialConfig.StopBits,
		"response_timeout": serialConfig.ResponseTimeout, "max_response_delay": serialConfig.MaxResponseDelay, "max_quiescence": serialConfig.MaxQuiescence,
	})
	if err != nil {
		t.Fatal(err)
	}
	var opts factoryOptions
	if err := json.Unmarshal(cfg.Options, &opts); err != nil {
		t.Fatal(err)
	}
	opts.Growatt.UnitID = serialConfig.UnitID
	cfg.Options, err = json.Marshal(map[string]any{"growatt_bms_rs485": opts.Growatt})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	factory := new(Factory)
	plans, err := factory.Plan(cfg)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- serveGrowattRTUReplay(peer, source.Exchanges) }()
	session := &growattTestSession{members: map[string]semdriver.NativeReader{}}
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	defer instance.Stop(ctx)
	assertGrowattReplayQuantities(t, session.batch, "publish1", source.Quantities["publish1"])
	operating := assertGrowattReplaySymbol(t, session.batch, "publish1", "storage.status.operating", source.OperatingStatus["publish1"])
	assertGrowattReplaySymbol(t, session.batch, "publish1", "storage.status.charge_direction", source.ChargeDirection["publish1"])
	observe := session.methods["observe-growatt-storage"]
	for _, step := range []string{"publish2", "publish3_soft_starting", "mcp-publish4"} {
		if _, err := observe(ctx, []byte(`{}`)); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if want, exists := source.Quantities[step]; exists {
			assertGrowattReplayQuantities(t, session.batch, step, want)
			current := assertGrowattReplaySymbol(t, session.batch, step, "storage.status.operating", source.OperatingStatus[step])
			if current != "" && current != operating {
				t.Fatalf("%s: operating fact identity changed from %s to %s", step, operating, current)
			}
		}
		assertGrowattReplaySymbol(t, session.batch, step, "storage.status.charge_direction", source.ChargeDirection[step])
		if step == "publish3_soft_starting" && !slices.Contains(session.batch.FactWithdrawals, operating) {
			t.Fatalf("%s: previous operating fact %s remains current", step, operating)
		}
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if !session.committed || len(session.batch.FactUpserts) == 0 {
		t.Fatal("Growatt fixture did not publish observations")
	}
}

func openGrowattReplayPTY(t *testing.T) (*os.File, string) {
	t.Helper()
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	peer := os.NewFile(uintptr(fd), "growatt-replay-pty")
	t.Cleanup(func() { _ = peer.Close() })
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/dev/pts/%d", number)
	linkedTerminal, err := os.OpenFile(path, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = linkedTerminal.Close() })
	return peer, path
}

func serveGrowattRTUReplay(peer io.ReadWriter, exchanges []growattRecordedRTUExchange) error {
	for _, exchange := range exchanges {
		expected, err := hex.DecodeString(exchange.Request)
		if err != nil {
			return err
		}
		frame := make([]byte, len(expected))
		if _, err := io.ReadFull(peer, frame); err != nil {
			return fmt.Errorf("%s: %w", exchange.Name, err)
		}
		if !bytes.Equal(expected, frame) {
			return fmt.Errorf("%s: expected %x, received %x", exchange.Name, expected, frame)
		}
		response, err := hex.DecodeString(exchange.Response)
		if err != nil {
			return err
		}
		if _, err := peer.Write(response); err != nil {
			return fmt.Errorf("%s: %w", exchange.Name, err)
		}
	}
	return nil
}

func assertGrowattReplayQuantities(t *testing.T, batch semreg.PublicationBatch, step string, want map[semreg.DefinitionID]semreg.Quantity) {
	t.Helper()
	got := make(map[semreg.DefinitionID]semreg.Quantity, len(want))
	for _, candidate := range batch.FactUpserts {
		if _, tracked := want[candidate.Key.FactID]; tracked && candidate.Value != nil && candidate.Value.Quantity != nil {
			if _, exists := got[candidate.Key.FactID]; exists {
				t.Fatalf("%s: ambiguous publication for %s", step, candidate.Key.FactID)
			}
			got[candidate.Key.FactID] = *candidate.Value.Quantity
		}
	}
	for id, quantity := range want {
		if got[id] != quantity {
			t.Errorf("%s %s: got %+v, want %+v", step, id, got[id], quantity)
		}
	}
}

func assertGrowattReplaySymbol(t *testing.T, batch semreg.PublicationBatch, step string, id semreg.DefinitionID, want *semreg.Symbol) semreg.CandidateID {
	t.Helper()
	var candidateID semreg.CandidateID
	for _, candidate := range batch.FactUpserts {
		if candidate.Key.FactID != id {
			continue
		}
		if candidateID != "" || want == nil || candidate.Value == nil || candidate.Value.Symbol == nil || *candidate.Value.Symbol != *want {
			t.Errorf("%s %s: unexpected publication %+v", step, id, candidate)
		}
		candidateID = candidate.CandidateID
	}
	if want != nil && candidateID == "" {
		t.Errorf("%s %s: missing symbol %+v", step, id, *want)
	}
	return candidateID
}
