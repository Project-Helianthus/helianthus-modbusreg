package driver

import (
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type sunSpecRTUTestSession struct {
	recordingTCPTestSession
	generation semreg.Uint64
}

func newSunSpecRTUTestSession(generation semreg.Uint64) *sunSpecRTUTestSession {
	return &sunSpecRTUTestSession{
		recordingTCPTestSession: recordingTCPTestSession{
			growattTestSession: growattTestSession{instance: "solar-east", members: map[string]semdriver.NativeReader{}},
			methods:            map[semdriver.MemberID]semdriver.NativeMethod{}, executors: map[string]semdriver.Executor{},
		},
		generation: generation,
	}
}

func (s *sunSpecRTUTestSession) Prepare(mutate func(*semreg.PublicationBatch)) (semreg.PublicationBatch, error) {
	return s.growattTestSession.Prepare(func(batch *semreg.PublicationBatch) {
		batch.SourceID = "source:solar-east"
		batch.SourceEpochID = semreg.SourceEpochID("epoch:solar-east:" + string(s.generation))
		batch.DriverGeneration = s.generation
		if mutate != nil {
			mutate(batch)
		}
	})
}
