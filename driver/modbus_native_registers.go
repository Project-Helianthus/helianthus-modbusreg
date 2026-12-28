package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	registerReadsPerSecond = 4
	registerReadTimeout    = 3 * time.Second
)

// nativeCalls are the native calls that use the connection of an instance.
type nativeCalls struct {
	mu       sync.Mutex
	lifetime context.Context
	cancel   context.CancelFunc
	running  sync.WaitGroup
}

// open admits calls until the instance is fenced.
func (c *nativeCalls) open(fenced *atomic.Bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if fenced.Load() {
		return errors.New("the Modbus TCP instance is fenced")
	}
	c.lifetime, c.cancel = context.WithCancel(context.Background())
	return nil
}

// run calls f with a context that ends with the instance.
func (c *nativeCalls) run(ctx context.Context, f func(context.Context) ([]byte, error)) ([]byte, error) {
	c.mu.Lock()
	lifetime := c.lifetime
	if err := lifetime.Err(); err != nil {
		c.mu.Unlock()
		return nil, err
	}
	c.running.Add(1)
	c.mu.Unlock()
	defer c.running.Done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(lifetime, cancel)()
	return f(ctx)
}

// end cancels the running calls and admits no other.
func (c *nativeCalls) end() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel != nil {
		c.cancel()
	}
}

// drain ends the calls and waits until the last one has left the connection.
// A call and a close that retire one connection together fail the close.
func (c *nativeCalls) drain() {
	c.end()
	c.running.Wait()
}

type registerReadInput struct {
	UnitID   *int `json:"unit_id"`
	Function *int `json:"function"`
	Offset   *int `json:"offset"`
	Quantity *int `json:"quantity"`
}

func (in registerReadInput) request() (byte, modbus.ReadRegistersRequest, error) {
	var none modbus.ReadRegistersRequest
	if in.UnitID == nil || in.Function == nil || in.Offset == nil || in.Quantity == nil {
		return 0, none, errors.New("a register read requires unit_id, function, offset and quantity")
	}
	unit, function, offset, quantity := *in.UnitID, *in.Function, *in.Offset, *in.Quantity
	switch {
	case unit < 1 || unit > 247:
		return 0, none, errors.New("unit_id must be 1 to 247")
	case function != int(modbus.FunctionReadHoldingRegisters) && function != int(modbus.FunctionReadInputRegisters):
		return 0, none, errors.New("function must be 3 or 4")
	case offset < 0 || offset > 65535:
		return 0, none, errors.New("offset must be 0 to 65535")
	case quantity < 1 || quantity > 125 || offset+quantity > 65536:
		return 0, none, errors.New("quantity must be 1 to 125 registers inside the address space")
	}
	request, err := modbus.NewReadRegistersRequest(modbus.FunctionCode(function), uint16(offset), uint16(quantity))
	return byte(unit), request, err
}

// registerReadResult names the values of one read. The endpoint appears only
// as a digest.
type registerReadResult struct {
	EndpointRef         string   `json:"endpoint_ref"`
	UnitID              byte     `json:"unit_id"`
	Function            byte     `json:"function"`
	Offset              uint16   `json:"offset"`
	Quantity            uint16   `json:"quantity"`
	Words               []uint16 `json:"words"`
	WireBytesHex        string   `json:"wire_bytes_hex"`
	WireResponseID      uint64   `json:"wire_response_id"`
	LogicalViewID       uint64   `json:"logical_view_id"`
	PhysicalRequestID   uint64   `json:"physical_request_id"`
	ConnectionID        uint64   `json:"connection_id"`
	TransportGeneration uint64   `json:"transport_generation"`
	PollGenerationID    uint64   `json:"poll_generation_id"`
	DeadlineIdentity    uint64   `json:"deadline_identity"`
}

func newRegisterReadResult(record modbusreg.LogicalViewRecord) registerReadResult {
	return registerReadResult{
		EndpointRef: endpointReference(record.Endpoint), UnitID: record.UnitID, Function: byte(record.RequestedFunction),
		Offset: record.LogicalOffset, Quantity: record.LogicalWordCount, Words: record.Words,
		WireBytesHex: hex.EncodeToString(record.WireResponseBytes), WireResponseID: record.WireResponseID,
		LogicalViewID: record.LogicalViewID, PhysicalRequestID: record.PhysicalRequestID, ConnectionID: record.ConnectionID,
		TransportGeneration: record.TransportGeneration, PollGenerationID: record.PollGeneration, DeadlineIdentity: record.DeadlineIdentity,
	}
}

func endpointReference(endpoint string) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(endpoint)))
}

// registerReadQuota admits a bounded number of reads in any one second.
type registerReadQuota struct {
	mu       sync.Mutex
	admitted [registerReadsPerSecond]time.Time
	oldest   int
}

func (q *registerReadQuota) take(now time.Time) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if first := q.admitted[q.oldest]; !first.IsZero() && now.Sub(first) < time.Second {
		return errors.New("the register read quota is exhausted")
	}
	q.admitted[q.oldest] = now
	q.oldest = (q.oldest + 1) % len(q.admitted)
	return nil
}

// registerRead declares read-registers. A call shares the connection, the
// request slot and the pacing of the instance.
func (a *tcpRegisterAccess) registerRead(calls *nativeCalls, registry semdriver.NativeRegistry, dialTimeout time.Duration) error {
	quota := new(registerReadQuota)
	spec := semdriver.MethodSpec{Local: "read-registers", Schema: "modbus.registers.read/v1", Scope: "diagnostic"}
	return registry.Method(registry.Root(), spec, func(ctx context.Context, arg []byte) ([]byte, error) {
		var input registerReadInput
		if err := decodeMethodInput(arg, &input); err != nil {
			return nil, err
		}
		unit, request, err := input.request()
		if err != nil {
			return nil, err
		}
		if err := quota.take(time.Now()); err != nil {
			return nil, err
		}
		return calls.run(ctx, func(ctx context.Context) ([]byte, error) {
			end := time.Now().Add(registerReadTimeout)
			view, err := a.readConnected(ctx, unit, request, dialTimeout, end)
			if err != nil {
				return nil, withoutEndpoint(err)
			}
			return json.Marshal(newRegisterReadResult(view.Record()))
		})
	})
}

// readConnected reads on the connection of the instance. The endpoint learns
// of a closed idle connection from the read that fails on it, so a read that
// loses the connection runs once more on the next one. A unit conflict or a
// device exception ends the call. The call has until end, which is
// apart from the deadline of its caller: a read that reaches end can still state
// what answered it, and a caller that gives up gets its own reason.
func (a *tcpRegisterAccess) readConnected(ctx context.Context, unit byte, request modbus.ReadRegistersRequest, dialTimeout time.Duration, end time.Time) (modbusreg.LogicalViewSnapshot, error) {
	connecting, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	for attempt := 0; ; attempt++ {
		if err := a.reconnect(connecting, dialTimeout); err != nil {
			return modbusreg.LogicalViewSnapshot{}, err
		}
		view, err := a.readUntil(ctx, unit, request, end)
		var conflict *unitConflictError
		if err == nil || errors.As(err, &conflict) || exceptionReply(err) != nil || attempt > 0 || connecting.Err() != nil || !a.endpoint.Snapshot().ReconnectRequired {
			return view, err
		}
	}
}

// withoutEndpoint formats the outcome recorded by the read. The text of a
// network error names the address of the endpoint, so a fixed text stands in
// its place.
func withoutEndpoint(err error) error {
	var conflict *unitConflictError
	if errors.As(err, &conflict) {
		return fmt.Errorf("the register read was refused: %s", conflict)
	}
	for _, ended := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, ended) {
			return fmt.Errorf("the register read ended without an answer: %w", ended)
		}
	}
	var network interface {
		error
		Timeout() bool
		Temporary() bool
	}
	if errors.As(err, &network) {
		return errors.New("the connection to the device failed")
	}
	return err
}

// decodeMethodInput admits one object with the declared fields only.
func decodeMethodInput(arg []byte, input any) error {
	arg = bytes.TrimSpace(arg)
	if len(arg) == 0 || arg[0] != '{' || decodeOperand(arg, input) != nil {
		return errors.New("the method input is not an object with the declared fields")
	}
	return nil
}
