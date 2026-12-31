// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package runner

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"strings"
	"sync"
	"testing"
)

// identityKey stands in for the AWS regional signing key.
var identityKey = sync.OnceValue(func() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}

	return key
})

func signIdentity(t *testing.T, instanceID string) (doc, sig string) {
	t.Helper()
	raw := []byte(`{"instanceId" : "` + instanceID + `"}`)
	sum := sha256.Sum256(raw)
	s, err := rsa.SignPKCS1v15(rand.Reader, identityKey(), crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}

	return base64.StdEncoding.EncodeToString(raw), base64.StdEncoding.EncodeToString(s)
}

func TestBootstrap_RejectsOtherInstanceIdentity(t *testing.T) {
	h, _ := displacedHarness(t, nil)
	doc, sig := signIdentity(t, "i-Yy")

	// A job on i-Yy knows the shared token and the ID of i-X.
	resp := h.bootstrapWith(t, map[string]any{
		"instance_id": "i-X", "identity_document": doc, "identity_signature": sig,
	})
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 401 || strings.Contains(string(body), "callback_token") {
		t.Fatalf("takeover: want 401, got %d: %s", resp.StatusCode, body)
	}

	// The rejected attempt must not burn the single-use token.
	if got := h.bootstrap(t, "i-X").StatusCode; got != 200 {
		t.Fatalf("real instance after the attempt: want 200, got %d", got)
	}
}

func TestBootstrap_RequiresIdentityDocument(t *testing.T) {
	h, _ := displacedHarness(t, nil)
	resp := h.bootstrapWith(t, map[string]any{"instance_id": "i-X"})
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 400 || !strings.Contains(string(body), "launch template of this pool is outdated") {
		t.Fatalf("want 400 naming the launch template, got %d: %s", resp.StatusCode, body)
	}

	if got := h.bootstrap(t, "i-X").StatusCode; got != 200 {
		t.Fatalf("after the attempt: want 200, got %d", got)
	}
}
