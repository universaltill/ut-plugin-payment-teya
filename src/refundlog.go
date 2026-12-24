package main

// What the till remembers of a refund (ut-docs#8548, review H1 and M1).
//
// Core allows another refund with a NEW key after a decline. So "declined" may
// be said only when it is certain that no part of this refund ever reached
// Teya. The record gives that certainty: it is written before the first call,
// covers the WHOLE refund (every card payment it is split over), and is kept,
// marked done, after the refund is finished.
//
// The host allows 1,024 storage keys a plugin and has no delete, so the records
// live in a fixed set of refundSlots places. A refund may use refundProbes of
// them, picked by its hash, and takes the emptiest: mostly a place of its own.
// A busy shop's refunds share places, up to refundsPerSlot each. A record goes
// only when its refund was never sent, or was finished refundKeep ago. No room,
// or a place that cannot be read: nothing is sent.

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
)

const (
	refundSlots  = 512
	refundProbes = 8
	// refundsPerSlot keeps a place far below the host's 64 KiB a value.
	refundsPerSlot = 200
	refundKeep     = 14 * 24 * time.Hour
	// refundSettle: how long after writing its mark a refund looks again that no
	// other refund took the same place at the same moment.
	refundSettle = 100 * time.Millisecond

	refundOpen   = "open"   // sent, or about to be: may be at Teya
	refundDone   = "done"   // Teya gave the last word on every part that was sent
	refundFailed = "failed" // Teya's final FAILURE, and no part was ever refunded
	refundClean  = "clean"  // refused before anything was sent

	// declineRefundNotSent: nothing was sent (refused before it left, or not recorded).
	declineRefundNotSent = "refund_not_sent"
)

type refundRec struct {
	Hash  string `json:"h"` // of the refund's event id: no payment id is stored
	State string `json:"s"`
	At    int64  `json:"at"`
}

var (
	errRefundUnreadable = errors.New("a refund record cannot be read")
	errRefundNoPlace    = errors.New("no free place for a refund record")
)

func refundHash(event string) string { return idemKey("refundrec", event) }

func refundSlotsOf(hash string) []string {
	var n uint64
	for _, b := range []byte(hash) { // the hash is evenly spread text: fold it
		n = n*31 + uint64(b)
	}
	out := make([]string, refundProbes)
	for i := range out {
		out[i] = fmt.Sprintf("refund%03d", (n+uint64(i))%refundSlots)
	}
	return out
}

// kept: the record still matters (its refund may be at Teya, or was finished a
// short time ago).
func (rec refundRec) kept(now time.Time) bool {
	switch rec.State {
	case refundClean:
		return false
	case refundDone, refundFailed:
		return now.Sub(time.Unix(rec.At, 0)) <= refundKeep
	}
	return true
}

func readRefunds(kv kvStore, slot string) ([]refundRec, error) {
	v, err := kv.read(slot)
	if err != nil {
		return nil, errRefundUnreadable
	}
	var l []refundRec
	if v != "" && json.Unmarshal([]byte(v), &l) != nil {
		return nil, errRefundUnreadable
	}
	for _, rec := range l {
		if rec.Hash == "" {
			return nil, errRefundUnreadable
		}
	}
	return l, nil
}

// refundIn is the state of hash in l ("" = never sent).
func refundIn(l []refundRec, hash string) string {
	for _, rec := range l {
		if rec.Hash == hash && rec.State != refundClean {
			return rec.State
		}
	}
	return ""
}

// putRefund reads slot right before it writes hash's state into it, and keeps
// the other refunds there. added=false: no room.
func putRefund(kv kvStore, clk clock, slot, hash, state string) (added bool, err error) {
	l, err := readRefunds(kv, slot)
	if err != nil {
		return false, err
	}
	out := make([]refundRec, 0, len(l)+1)
	for _, rec := range l {
		if rec.Hash != hash && rec.kept(clk.now()) {
			out = append(out, rec)
		}
	}
	if len(out) >= refundsPerSlot {
		return false, nil
	}
	b, _ := json.Marshal(append(out, refundRec{Hash: hash, State: state, At: clk.now().Unix()}))
	return true, kv.put(slot, b)
}

// claimRefund marks the refund open and returns its place. before is the state
// an earlier call of this refund left ("" = none can have reached Teya).
func claimRefund(kv kvStore, clk clock, event string) (slot, before string, err error) {
	hash := refundHash(event)
	for try := 0; try < refundProbes; try++ {
		slot, least := "", refundsPerSlot
		for _, s := range refundSlotsOf(hash) {
			l, err := readRefunds(kv, s)
			if err != nil {
				return "", "", err // it could be ours
			}
			if state := refundIn(l, hash); state != "" {
				return s, state, nil
			}
			n := 0
			for _, rec := range l {
				if rec.kept(clk.now()) {
					n++
				}
			}
			if n < least {
				slot, least = s, n
			}
		}
		if slot == "" {
			return "", "", errRefundNoPlace
		}
		if added, err := putRefund(kv, clk, slot, hash, refundOpen); err != nil {
			return "", "", err
		} else if !added {
			continue // it filled up in between
		}
		// Another refund may have read the place before our write and written it
		// after: look again.
		clk.sleep(refundSettle)
		l, err := readRefunds(kv, slot)
		if err != nil {
			return "", "", err
		}
		if refundIn(l, hash) != "" {
			return slot, "", nil
		}
	}
	return "", "", errRefundNoPlace
}

// refundKey is the Idempotency-Key of one part of a refund.
func refundKey(event string, l refundLeg) string {
	return idemKey("refund", event, l.ref, strconv.FormatInt(l.amount, 10))
}
