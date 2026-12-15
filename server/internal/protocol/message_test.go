package protocol

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestSharedContract(t *testing.T) {
	const dir = "../../../protocol/v1/"
	b, err := os.ReadFile(dir + "fixtures/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var corpus struct {
		Now        time.Time
		Session    int32 `json:"session_epoch"`
		Leader     int32 `json:"leader_epoch"`
		Generation int32
		Cases      []struct {
			Name, Result string
			Valid        bool `json:"schema_valid"`
			Message      json.RawMessage
		}
	}
	if err = json.Unmarshal(b, &corpus); err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	schema, err := c.Compile(dir + "messages.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[any]bool{}
	for _, tc := range corpus.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			j, err := jsonschema.UnmarshalJSON(bytes.NewReader(tc.Message))
			if err != nil {
				t.Fatal(err)
			}
			if err = schema.Validate(j); (err == nil) != tc.Valid {
				t.Fatalf("schema result: %v", err)
			}
			msg, err := Decode(tc.Message)
			result := "accept"
			var key any
			if err != nil {
				result = "invalid"
			} else {
				switch m := msg.(type) {
				case *Heartbeat:
					if m.SessionEpoch != corpus.Session {
						result = "stale"
					}
					key = m.Seq
				case *Offer:
					result = m.CheckOffer(corpus.Session, corpus.Leader, corpus.Generation, corpus.Now)
					key = m.CommandID
				}
				if key != nil && result == "accept" {
					if seen[key] {
						result = "duplicate"
					}
					seen[key] = true
				}
			}
			if result != tc.Result {
				t.Fatalf("got %s, want %s", result, tc.Result)
			}
		})
	}
}

func TestRejectInvalidFrame(t *testing.T) {
	for _, data := range [][]byte{
		make([]byte, MaxBytes+1),
		[]byte(`{"v":1,"type":"hello","device_id":"node","device_id":"other"}`),
		[]byte(`{"v":1,"Type":"hello","device_id":"node"}`),
		[]byte(`{"v":1,"type":"hello","device_id":"node"}{}`),
	} {
		if _, err := Decode(data); err == nil {
			t.Error("accepted malformed frame")
		}
	}
}
