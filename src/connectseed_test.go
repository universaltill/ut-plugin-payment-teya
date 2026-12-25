package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

// cloudTeyaSeedDigest is the reviewed pin of the cloud's Teya seed:
// ut-cloud internal/providerconnect/descriptors/teya.json, pinned in
// internal/providerconnect/descriptor.go reviewedSeeds["teya.json"]
// (live since ut-cloud dde07c4b8, train 2026-12-24-c). The manifest's
// connect block must be canonical-equal to that seed: the day the cloud
// ingests release blocks, a different block would be refused or would widen
// the relay allow-list. Change the block only together with the seed (a
// reviewed cloud change) and then this pin.
const cloudTeyaSeedDigest = "537e63f63490e874fced19f3aeddb1b9aaa18db26638975a4a60786536ca3ddd"

// canonicalDigest mirrors ut-cloud descriptor.go canonical + digest: decode
// with UseNumber, re-encode with encoding/json (sorted keys, no spaces),
// sha256, hex.
func canonicalDigest(raw []byte) (string, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return "", err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

func TestManifestConnectBlockEqualsTheCloudSeed(t *testing.T) {
	raw, err := os.ReadFile("../manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Connect json.RawMessage `json:"connect"`
	}
	if err := json.Unmarshal(raw, &m); err != nil || len(m.Connect) == 0 {
		t.Fatalf("manifest connect: %v", err)
	}
	got, err := canonicalDigest(m.Connect)
	if err != nil {
		t.Fatal(err)
	}
	if got != cloudTeyaSeedDigest {
		t.Fatalf("connect block digest %s, the cloud seed is %s", got, cloudTeyaSeedDigest)
	}
}
