package main

// What the till remembers of a refund (ut-docs#8548, review H1 and M1).
//
// Core allows another refund with a NEW key after a decline. So "declined" may
// be said only when it is certain that no part of this refund ever reached
// Teya. The record gives that certainty: it is written before the first call,
// covers the WHOLE refund (every card payment it is split over), and is kept,
// marked done, after the refund is finished.
//
// Every refund has its own storage key. The host allows 1,024 keys a plugin and
// has no delete, so the keys are a fixed set of refundSlots places; a refund may
// use refundProbes of them, picked by its hash. A place is used again only when
// its refund was never sent, or was finished refundKeep ago. No free place, or
// one that cannot be read: nothing is sent.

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
	refundKeep   = 14 * 24 * time.Hour
	// refundSettle: how long after writing its mark a refund looks again that no
	// other refund took the same place at the same moment.
	refundSettle = 100 * time.Millisecond

	refundOpen  = "open"  // sent, or about to be: may be at Teya
	refundDone  = "done"  // Teya gave the last word on every part that was sent
	refundClean = "clean" // refused before anything was sent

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

func putRefund(kv kvStore, clk clock, slot, hash, state string) error {
	b, _ := json.Marshal(refundRec{Hash: hash, State: state, At: clk.now().Unix()})
	return kv.put(slot, b)
}

func readRefund(kv kvStore, slot string) (refundRec, error) {
	var rec refundRec
	v, err := kv.read(slot)
	if err != nil {
		return rec, errRefundUnreadable
	}
	if v != "" && (json.Unmarshal([]byte(v), &rec) != nil || rec.Hash == "") {
		return rec, errRefundUnreadable
	}
	return rec, nil
}

// claimRefund marks the refund open and returns its place. sentBefore: an
// earlier call of this refund may have reached Teya.
func claimRefund(kv kvStore, clk clock, event string) (slot string, sentBefore bool, err error) {
	hash := refundHash(event)
	slots := refundSlotsOf(hash)
	recs := make([]refundRec, len(slots))
	for i, s := range slots {
		if recs[i], err = readRefund(kv, s); err != nil {
			return "", false, err // it could be ours
		}
	}
	for i, s := range slots {
		if recs[i].Hash == hash && recs[i].State != refundClean {
			return s, true, nil
		}
	}
	for i, s := range slots {
		old := recs[i].State == refundDone && clk.now().Sub(time.Unix(recs[i].At, 0)) > refundKeep
		if recs[i].Hash != "" && recs[i].State != refundClean && !old {
			continue
		}
		if err := putRefund(kv, clk, s, hash, refundOpen); err != nil {
			return "", false, err
		}
		clk.sleep(refundSettle)
		if now, err := readRefund(kv, s); err != nil {
			return "", false, err
		} else if now.Hash == hash {
			return s, false, nil
		}
	}
	return "", false, errRefundNoPlace
}

// refundKey is the Idempotency-Key of one part of a refund.
func refundKey(event string, l refundLeg) string {
	return idemKey("refund", event, l.ref, strconv.FormatInt(l.amount, 10))
}
