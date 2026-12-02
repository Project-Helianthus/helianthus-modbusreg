package driver

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedSunSpecRetainsRevisionQualifiedBESSMethods(t *testing.T) {
	listener := mixedReplayListener(t)
	image := sunSpecStorageTestImage(t)
	// Append the three BESS models after the six original model occurrences.
	image = append(image[:len(image)-2], make([]uint16, 64+60+64+2)...)
	const base, bank, str = 312, 376, 436
	image[base], image[base+1], image[base+56] = 802, 62, 0xffff
	image[bank], image[bank+1], image[bank+2] = 803, 58, 1
	image[str], image[str+1], image[str+2], image[str+3] = 804, 62, 9, 1
	image[len(image)-2] = 0xffff
	var requests atomic.Int32
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = peer.Close() }()
		serveSunSpecRegisters(peer, image, &requests)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	factory := new(Factory)
	plans, err := factory.Plan(sunSpecTestConfig(mixedReplayTransport(t, listener)))
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Stop(context.Background())
	session := &recordingTCPTestSession{
		growattTestSession: growattTestSession{instance: "solar-east", members: map[string]semdriver.NativeReader{}},
		methods:            map[semdriver.MemberID]semdriver.NativeMethod{},
		executors:          map[string]semdriver.Executor{},
	}
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	for _, method := range []semdriver.MemberID{"east.m802.o7.AlmRst", "east.m803.o8.string1.StrSetCon", "east.m804.o9.SetCon"} {
		if session.methods[method] == nil {
			t.Errorf("managed startup omitted %s", method)
		}
	}
	if session.methods["east.m804.o9.SetEna"] != nil {
		t.Error("managed startup registered the unqualified Model 804 enable command")
	}
}
