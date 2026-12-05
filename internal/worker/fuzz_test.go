package worker

import (
	"bytes"
	"encoding/json"
	"testing"
	"unicode/utf8"
)

func FuzzReadEnvelope(f *testing.F) {
	hdr := validFencing()
	hello, _ := NewEnvelope(MsgHello, "req-1", 1, &hdr, HelloPayload{AgentType: "coding"})
	helloBytes, _ := json.Marshal(hello)
	ping, _ := NewEnvelope(MsgPing, "req-2", 2, nil, PingPayload{TimestampUnix: 42})
	pingBytes, _ := json.Marshal(ping)

	f.Add(append(append([]byte{}, helloBytes...), '\n'))
	f.Add(append(append([]byte{}, pingBytes...), '\n'))
	f.Add([]byte("\n"))
	f.Add([]byte("{"))
	f.Add([]byte{0xff, 0xfe, '\n'})
	f.Add([]byte(`{"version":2,"type":"ping","request_id":"r1","seq":1}` + "\n"))
	f.Add([]byte(`{"version":1,"type":"execute","request_id":"r1","seq":1}` + "\n"))

	f.Fuzz(func(t *testing.T, data []byte) {
		fr := NewFrameReader(bytes.NewReader(data))
		for {
			env, err := fr.ReadEnvelope()
			if err != nil {
				return
			}
			if env.Version != ProtocolVersion {
				t.Fatalf("accepted invalid version %d", env.Version)
			}
			if !env.Type.IsValid() {
				t.Fatalf("accepted invalid type %q", env.Type)
			}
			if env.Seq == 0 {
				t.Fatalf("accepted seq == 0")
			}
			if _, err := env.DecodePayload(); err != nil {
				t.Fatalf("ReadEnvelope accepted invalid payload: %v", err)
			}
		}
	})
}

func FuzzFrameRoundTrip(f *testing.F) {
	f.Add("proj-1", "worker-1", "inst-1", int64(1), "asgn-1", "run-1", 123, "b1", "p1", "step-1", "summary text")
	f.Add("", "worker-1", "inst-1", int64(0), "asgn-1", "run-1", 0, "b1", "p1", "", "")

	f.Fuzz(func(t *testing.T, proj, wid, inst string, epoch int64, asgn, run string, pid int, boot, pboot, stepID, summary string) {
		hdr := FencingHeader{
			ProjectID:        proj,
			WorkerID:         wid,
			WorkerInstanceID: inst,
			WorkerEpoch:      epoch,
			AssignmentID:     asgn,
			RunID:            run,
			PID:              pid,
			BootNonce:        boot,
			ParentBootNonce:  pboot,
		}
		env, err := NewEnvelope(MsgResult, "req-fuzz", 1, &hdr, ResultPayload{
			StepID:   stepID,
			Success:  true,
			Summary:  summary,
			ExitCode: 0,
		})
		if err != nil {
			return
		}
		var buf bytes.Buffer
		fw := NewFrameWriter(&buf)
		if _, err := fw.WriteEnvelope(env); err != nil {
			return
		}
		if !utf8.Valid(buf.Bytes()) {
			t.Fatalf("FrameWriter produced invalid UTF-8")
		}
		if buf.Len()-1 > MaxFrameSize {
			t.Fatalf("FrameWriter exceeded MaxFrameSize: %d", buf.Len()-1)
		}
		fr := NewFrameReader(&buf)
		got, err := fr.ReadEnvelope()
		if err != nil {
			t.Fatalf("FrameReader rejected FrameWriter output: %v", err)
		}
		if got.RequestID != env.RequestID || got.Seq != env.Seq || got.Type != env.Type {
			t.Fatalf("round-trip mismatch: got %+v, want %+v", got, env)
		}
	})
}
