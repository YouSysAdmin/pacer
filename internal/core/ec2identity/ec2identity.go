// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

// Package ec2identity verifies EC2 instance identity documents, the
// AWS-signed statement of which instance a caller is running on.
//
// The certs directory holds the RSA certificate of each region from
// https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/regions-certs.html
package ec2identity

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"embed"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
)

//go:embed certs/*.crt
var certs embed.FS

// ErrInvalid covers every document that does not prove the claimed
// instance ID.
var ErrInvalid = errors.New("invalid instance identity document")

// Verifier checks documents signed by one region.
type Verifier struct {
	key *rsa.PublicKey
}

// New returns the verifier for region, or an error when the region has
// no embedded certificate.
func New(region string) (*Verifier, error) {
	raw, err := certs.ReadFile("certs/" + region + ".crt")
	if err != nil {
		return nil, fmt.Errorf("no EC2 identity certificate for region %q", region)
	}

	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("region %q: malformed certificate", region)
	}

	// Expiry is not checked: the key is pinned, not chained to a CA.
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("region %q: parse certificate: %w", region, err)
	}

	key, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("region %q: certificate key is not RSA", region)
	}

	return NewWithKey(key), nil
}

// NewWithKey returns a verifier for documents signed by key.
func NewWithKey(key *rsa.PublicKey) *Verifier {
	return &Verifier{key: key}
}

// Verify checks that AWS signed the document and that it names
// instanceID. Both document and signature are base64. The signature
// covers the exact document bytes IMDS returned.
func (v *Verifier) Verify(document, signature, instanceID string) error {
	if v == nil {
		return errors.New("instance identity verifier not configured")
	}

	doc, err := base64.StdEncoding.DecodeString(document)
	if err != nil {
		return fmt.Errorf("%w: document is not base64", ErrInvalid)
	}

	sig, err := base64.StdEncoding.DecodeString(signature)
	if err != nil {
		return fmt.Errorf("%w: signature is not base64", ErrInvalid)
	}

	sum := sha256.Sum256(doc)
	if err := rsa.VerifyPKCS1v15(v.key, crypto.SHA256, sum[:], sig); err != nil {
		return fmt.Errorf("%w: signature mismatch", ErrInvalid)
	}

	var body struct {
		InstanceID string `json:"instanceId"`
	}
	if err := json.Unmarshal(doc, &body); err != nil {
		return fmt.Errorf("%w: document is not JSON", ErrInvalid)
	}

	if body.InstanceID == "" || body.InstanceID != instanceID {
		return fmt.Errorf("%w: issued to another instance", ErrInvalid)
	}

	return nil
}
