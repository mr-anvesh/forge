// Package protocol defines the flat, versioned messages shared with the Rust agent.
package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"time"
)

const MaxBytes = 16 << 10
const timeFormat = "2006-01-02T15:04:05Z"

var identifier = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9._-]{0,95}$")
var ErrInvalid = errors.New("invalid v1 message")

type Header struct {
	V        int    `json:"v"`
	Type     string `json:"type"`
	DeviceID string `json:"device_id"`
}

type Welcome struct {
	Header
	SessionEpoch int32 `json:"session_epoch"`
}
type Ack struct {
	Welcome
	Seq int32 `json:"seq"`
}
type Heartbeat struct {
	Ack
	Arch      string `json:"arch"`
	Template  string `json:"template"`
	Driver    string `json:"driver"`
	Capacity  int32  `json:"capacity"`
	Preparing int32  `json:"preparing"`
	Ready     int32  `json:"ready"`
	Claimed   int32  `json:"claimed"`
	Retiring  int32  `json:"retiring"`
}

type Offer struct {
	Welcome
	CommandID       string `json:"command_id"`
	LeaderEpoch     int32  `json:"leader_epoch"`
	Slot            int32  `json:"slot"`
	LeaseID         string `json:"lease_id"`
	Generation      int32  `json:"generation"`
	Arch            string `json:"arch"`
	Template        string `json:"template"`
	VCPU            int32  `json:"vcpu"`
	MemoryMiB       int32  `json:"memory_mib"`
	DiskGiB         int32  `json:"disk_gib"`
	OfferExpiresAt  string `json:"offer_expires_at"`
	HardDeadline    string `json:"hard_deadline"`
	QuoteID         string `json:"quote_id"`
	MaxMicrocredits int64  `json:"max_microcredits"`
}

func validArch(a string) bool { return a == "arm64" || a == "x64" }

// All v1 fields are required, even zero-valued counters. Reject duplicate
// keys and case aliases that encoding/json would otherwise silently accept.
func exactFields(data []byte, target any) bool {
	expected, _ := json.Marshal(target)
	var fields map[string]json.RawMessage
	if json.Unmarshal(expected, &fields) != nil {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(data))
	if tok, e := d.Token(); e != nil || tok != json.Delim('{') {
		return false
	}
	for d.More() {
		k, e := d.Token()
		key, ok := k.(string)
		if e != nil || !ok || fields[key] == nil {
			return false
		}
		delete(fields, key)
		v, e := d.Token()
		if e != nil || v == nil {
			return false
		}
		if _, nested := v.(json.Delim); nested {
			return false
		}
	}
	if _, e := d.Token(); e != nil {
		return false
	}
	_, e := d.Token()
	return e == io.EOF && len(fields) == 0
}

func Decode(data []byte) (any, error) {
	var h Header
	if len(data) > MaxBytes || json.Unmarshal(data, &h) != nil || h.V != 1 || !ValidID(h.DeviceID) {
		return nil, ErrInvalid
	}
	var value any
	switch h.Type {
	case "hello":
		value = &Header{}
	case "welcome":
		value = &Welcome{}
	case "heartbeat":
		value = &Heartbeat{}
	case "ack":
		value = &Ack{}
	case "offer":
		value = &Offer{}
	default:
		return nil, ErrInvalid
	}
	if !exactFields(data, value) || json.Unmarshal(data, value) != nil {
		return nil, ErrInvalid
	}
	switch m := value.(type) {
	case *Welcome:
		if m.SessionEpoch < 1 {
			return nil, ErrInvalid
		}
	case *Ack:
		if m.SessionEpoch < 1 || m.Seq < 1 {
			return nil, ErrInvalid
		}
	case *Heartbeat:
		used := int64(m.Preparing) + int64(m.Ready) + int64(m.Claimed) + int64(m.Retiring)
		if m.SessionEpoch < 1 || m.Seq < 1 || !validArch(m.Arch) ||
			!ValidID(m.Template) || !ValidID(m.Driver) ||
			min(m.Preparing, m.Ready, m.Claimed, m.Retiring) < 0 || used > int64(m.Capacity) {
			return nil, ErrInvalid
		}
	case *Offer:
		exp, e1 := time.Parse(timeFormat, m.OfferExpiresAt)
		limit, e2 := time.Parse(timeFormat, m.HardDeadline)
		if e1 != nil || e2 != nil || len(m.HardDeadline) != 20 ||
			len(m.OfferExpiresAt) != 20 || !exp.Before(limit) ||
			!validArch(m.Arch) || m.Slot < 0 ||
			min(m.SessionEpoch, m.LeaderEpoch, m.Generation, m.VCPU, m.MemoryMiB, m.DiskGiB) < 1 ||
			m.MaxMicrocredits < 1 || m.MaxMicrocredits > 1<<53-1 {
			return nil, ErrInvalid
		}
		for _, id := range []string{m.Template, m.CommandID, m.LeaseID, m.QuoteID} {
			if !ValidID(id) {
				return nil, ErrInvalid
			}
		}
	}
	return value, nil
}

// CheckOffer gates processing before the agent can claim a slot.
func (o Offer) CheckOffer(session, leader, generation int32, now time.Time) string {
	if o.SessionEpoch != session || o.LeaderEpoch != leader || o.Generation != generation {
		return "stale"
	}
	exp, _ := time.Parse(timeFormat, o.OfferExpiresAt)
	if !now.Before(exp) {
		return "expired"
	}
	return "accept"
}

func ValidID(s string) bool { return identifier.MatchString(s) }

// Launch is an in-memory extension of an assignment snapshot. It must
// never be persisted alongside the offer or included in diagnostics.
type Launch struct {
	CommandID string `json:"command_id"`
	VM        string `json:"vm"`
	Config    string `json:"jit_config"`
}
