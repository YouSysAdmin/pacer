// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package ec2identity

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func sign(t *testing.T, key *rsa.PrivateKey, doc string) (string, string) {
	t.Helper()
	sum := sha256.Sum256([]byte(doc))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}

	return base64.StdEncoding.EncodeToString([]byte(doc)), base64.StdEncoding.EncodeToString(sig)
}

func TestVerify(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	v := NewWithKey(&key.PublicKey)
	doc, sig := sign(t, key, `{"instanceId" : "i-a", "region" : "us-east-1"}`)
	if err := v.Verify(doc, sig, "i-a"); err != nil {
		t.Fatalf("valid document rejected: %v", err)
	}

	tampered := base64.StdEncoding.EncodeToString([]byte(`{"instanceId" : "i-b", "region" : "us-east-1"}`))
	foreignDoc, foreignSig := sign(t, other, `{"instanceId":"i-a"}`)
	noIDDoc, noIDSig := sign(t, key, `{}`)
	textDoc, textSig := sign(t, key, `not json`)

	for name, tc := range map[string]struct{ doc, sig, id string }{
		"another instance":  {doc, sig, "i-b"},
		"tampered document": {tampered, sig, "i-b"},
		"foreign key":       {foreignDoc, foreignSig, "i-a"},
		"no instance id":    {noIDDoc, noIDSig, ""},
		"not json":          {textDoc, textSig, "i-a"},
		"bad doc base64":    {"%%%", sig, "i-a"},
		"bad sig base64":    {doc, "%%%", "i-a"},
		"empty":             {"", "", "i-a"},
	} {
		if err := v.Verify(tc.doc, tc.sig, tc.id); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
}

func TestVerify_NilVerifierFailsClosed(t *testing.T) {
	var v *Verifier
	if err := v.Verify("", "", ""); err == nil {
		t.Fatal("a missing verifier must reject")
	}
}

func TestNew_EveryEmbeddedCertLoads(t *testing.T) {
	entries, err := certs.ReadDir("certs")
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) < 40 {
		t.Fatalf("want at least 40 regions, got %d", len(entries))
	}

	for _, e := range entries {
		region := strings.TrimSuffix(e.Name(), ".crt")
		if _, err := New(region); err != nil {
			t.Errorf("%s: %v", region, err)
		}
	}

	if _, err := New("xx-nowhere-1"); err == nil {
		t.Error("an unknown region must fail")
	}
}
