package replay

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbusreg/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type sunSpecReplayRead struct {
	Step             string
	Unit, Function   byte
	Offset, Quantity uint16
	Words            string `json:"words_hex"`
}

type sunSpecReplayInput struct {
	Unit  byte   `json:"unit_id"`
	Base  uint16 `json:"register_base"`
	Chain string `json:"chain_words_hex"`
}

func TestSunSpecSessionRefresh(t *testing.T) {
	raw, err := os.ReadFile("testdata/sessions.json")
	if err != nil {
		t.Fatal(err)
	}
	var source struct {
		Input struct {
			sunSpecReplayInput
			Incarnations []struct {
				Polls []struct {
					Millis  int `json:"clock_offset_ms"`
					Patches []struct {
						Index int
						Words string `json:"words_hex"`
					} `json:"patch_words"`
				}
			}
		}
		Acquisitions, Sends []sunSpecReplayRead
	}
	if err := json.Unmarshal(raw, &source); err != nil {
		t.Fatal(err)
	}
	image, err := hex.DecodeString(source.Input.Chain)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	polls := source.Input.Incarnations[0].Polls
	patch := polls[1].Patches[0]
	refreshWords, err := hex.DecodeString(patch.Words)
	if err != nil {
		t.Fatal(err)
	}
	cfg := sunSpecReplayConfig(t, listener, source.Input.Unit, time.Duration(polls[1].Millis-polls[0].Millis)*time.Millisecond)
	done := make(chan []sunSpecReplayRead, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			done <- nil
			return
		}
		defer peer.Close()
		done <- serveSunSpecSessionReads(peer, source.Input.Base, image, patch.Index, refreshWords, len(source.Sends))
	}()

	factory := sunSpecReplaySessionFactory{Factory: new(modbus.Factory), ready: make(chan semdriver.Session, 1)}
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(), Instances: []life.InstanceConfig{{Driver: "modbusreg", Instance: semdriver.InstanceKey(cfg.Instance), Enabled: true, Config: cfg}}}, runtime.HostOptions{}, factory)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close(context.Background())
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	var session semdriver.Session
	select {
	case session = <-factory.ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var actual []sunSpecReplayRead
	select {
	case actual = <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	var cut semdriver.SemanticCut
	for {
		cut, err = session.SemanticInput().Capture(ctx, semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		refreshed := false
		for _, snap := range cut.Snapshots {
			for _, fact := range snap.Facts {
				refreshed = refreshed || fact.Key.FactID == "pv.ac.aggregate_active_power" && len(fact.Candidates) == 1 && fact.Candidates[0].Revision == "2"
			}
		}
		if refreshed {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("no refresh published")
		case <-time.After(5 * time.Millisecond):
		}
	}
	old := make([]sunSpecReplayRead, 0)
	for index, send := range source.Sends {
		send.Step = ""
		send.Words = source.Acquisitions[index].Words
		old = append(old, send)
	}
	if !slices.Equal(old, actual) {
		t.Fatalf("indexed native first cycle differs: donor %d reads destination %d\nold=%v\nnew=%v", len(old), len(actual), sunSpecRequestLabels(old), sunSpecRequestLabels(actual))
	}
	t.Logf("%d equal request/response word slices with actual inverter refresh publication", len(actual))
}

func sunSpecRequestLabels(reads []sunSpecReplayRead) []string {
	labels := make([]string, 0, len(reads))
	for _, read := range reads {
		labels = append(labels, fmt.Sprintf("%d:%d/%d/%d", read.Unit, read.Function, read.Offset, read.Quantity))
	}
	return labels
}

func serveSunSpecSessionReads(peer net.Conn, base uint16, image []byte, patchIndex int, refreshWords []byte, total int) []sunSpecReplayRead {
	var reads []sunSpecReplayRead
	request := make([]byte, 12)
	for len(reads) < total {
		if len(reads) == total/2 {
			copy(image[patchIndex*2:], refreshWords)
		}
		if _, err := io.ReadFull(peer, request); err != nil {
			return reads
		}
		addr := binary.BigEndian.Uint16(request[8:10])
		count := binary.BigEndian.Uint16(request[10:12])
		first := (int(addr) - int(base)) * 2
		end := first + int(count)*2
		read := sunSpecReplayRead{Unit: request[6], Function: request[7], Offset: addr, Quantity: count}
		if first < 0 || end > len(image) || count == 0 || request[7] != 3 {
			return append(reads, read)
		}
		read.Words = hex.EncodeToString(image[first:end])
		reads = append(reads, read)
		response := make([]byte, 9+end-first)
		copy(response[:8], request[:8])
		binary.BigEndian.PutUint16(response[4:6], uint16(len(response)-6))
		response[8] = byte(end - first)
		copy(response[9:], image[first:end])
		if _, err := peer.Write(response); err != nil {
			return reads
		}
	}
	return reads
}

type sunSpecReplaySessionFactory struct {
	*modbus.Factory
	ready chan semdriver.Session
}

func (f sunSpecReplaySessionFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	return sunSpecReplaySessionInstance{Instance: instance, ready: f.ready}, nil
}

type sunSpecReplaySessionInstance struct {
	semdriver.Instance
	ready chan semdriver.Session
}

func (i sunSpecReplaySessionInstance) Start(ctx context.Context, session semdriver.Session) error {
	if err := i.Instance.Start(ctx, session); err != nil {
		return err
	}
	i.ready <- session
	return nil
}

func sunSpecReplayConfig(t *testing.T, listener net.Listener, unit byte, cycle time.Duration) semdriver.Config {
	t.Helper()
	transport, err := json.Marshal(struct {
		Endpoint    string        `json:"endpoint"`
		DialTimeout time.Duration `json:"dial_timeout"`
	}{"tcp://" + listener.Addr().String(), time.Second})
	if err != nil {
		t.Fatal(err)
	}
	options := fmt.Sprintf(`{"label":"Solar", "family":"sunspec", "units":[%d],
        "pacing":{"cycle":%d,"backoff_floor":%d,"backoff_ceiling":%d},
        "pv":{"system":"solar-array","freshness":{"policy_id":"test.pv","version":"1.0.0",
            "fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}}`,
		unit, cycle, time.Second, 30*time.Second)
	return semdriver.Config{Instance: "solar-east", Enabled: true, Transport: transport, Options: json.RawMessage(options)}
}
