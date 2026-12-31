// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package oidc

import (
	"fmt"
	"slices"
	"strings"
)

// googleIssuer is the one issuer shared by every Google account.
const googleIssuer = "https://accounts.google.com"

// Admit checks the allowlist surface against the ID-token claims.
// Returns nil when the user is admitted, or a deny error suitable
// for showing to operators in audit logs (NOT to the end user, who
// should see a generic "access denied" so we don't leak which leg
// failed).
//
// Order of checks:
//  1. email_verified (if RequireEmailVerified, and an explicit false
//     whenever an email list decides)
//  2. allowed_emails (most specific)
//  3. allowed_domains
//  4. allowed_groups (operator-supplied claim name)
//
// All-empty allowlists pass automatically - the IdP is the gate.
func (p *Provider) Admit(c *Claims) error {
	cfg := p.cfg
	if cfg.RequireEmailVerified && !c.EmailIsVerified() {
		return fmt.Errorf("email_verified is false or missing on id_token")
	}

	usesEmail := len(cfg.AllowedEmails) > 0 || len(cfg.AllowedDomains) > 0
	if usesEmail && c.EmailVerified != nil && !c.EmailIsVerified() {
		return fmt.Errorf("email_verified=false on id_token, refusing to match the email allowlist")
	}

	if err := p.AdmitEmail(c.Email); err != nil {
		return err
	}

	if err := p.admitGoogleDomain(c); err != nil {
		return err
	}

	// explicit-email match short-circuits the group check (operator
	// listed this exact address).
	if len(cfg.AllowedEmails) > 0 {
		return nil
	}

	if len(cfg.AllowedGroups) > 0 {
		groups := extractGroups(c.Raw, cfg.GroupsClaim)
		if len(groups) == 0 {
			return fmt.Errorf("allowed_groups set but claim %q is empty/missing on id_token", cfg.GroupsClaim)
		}

		// Case-insensitive match: AllowedGroups are pre-lowered by
		// config.Validate(). Lower the IdP-supplied claim values here
		// rather than mutating cfg or pre-walking. Most IdPs
		// (Cognito, Keycloak) ship uppercase role names, so this is
		// the path that actually fires in practice.
		matched := false
		for _, g := range groups {
			if contains(cfg.AllowedGroups, strings.ToLower(strings.TrimSpace(g))) {
				matched = true
				break
			}
		}

		if !matched {
			return fmt.Errorf("none of user's groups %v overlap allowed_groups", groups)
		}
	}

	return nil
}

// admitGoogleDomain backs allowed_domains with the hd claim when the
// IdP is Google. A personal Google account can carry a company address
// and outlive the Workspace account, but only Workspace members get hd.
func (p *Provider) admitGoogleDomain(c *Claims) error {
	cfg := p.cfg
	if cfg.Issuer != googleIssuer || len(cfg.AllowedDomains) == 0 || len(cfg.AllowedEmails) > 0 {
		return nil
	}

	hd, _ := c.Raw["hd"].(string)
	if hd == "" {
		return fmt.Errorf("google account %q is not a Workspace member (no hd claim)", c.Email)
	}

	if !contains(cfg.AllowedDomains, strings.ToLower(hd)) {
		return fmt.Errorf("google Workspace domain %q not on allowed_domains list", hd)
	}

	return nil
}

// AdmitEmail checks the allowed_emails and allowed_domains legs alone.
// The auth middleware repeats it on every request, so taking someone
// off those lists ends their live session.
func (p *Provider) AdmitEmail(email string) error {
	cfg := p.cfg
	email = strings.ToLower(strings.TrimSpace(email))

	if len(cfg.AllowedEmails) > 0 {
		if email == "" {
			return fmt.Errorf("allowed_emails set but id_token has no email claim")
		}

		if !contains(cfg.AllowedEmails, email) {
			return fmt.Errorf("email %q not on allowed_emails list", email)
		}

		return nil
	}

	if len(cfg.AllowedDomains) > 0 {
		if email == "" {
			return fmt.Errorf("allowed_domains set but id_token has no email claim")
		}

		_, domain, found := strings.CutLast(email, "@")
		if !found || domain == "" {
			return fmt.Errorf("malformed email %q", email)
		}

		if !contains(cfg.AllowedDomains, domain) {
			return fmt.Errorf("domain %q not on allowed_domains list", domain)
		}
	}

	return nil
}

func contains(ss []string, want string) bool {
	return slices.Contains(ss, want)
}

// extractGroups reads the claim by name and coerces []string from the
// shapes IdPs commonly use. Tolerates []interface{}, []string, single
// string. Returns nil when the claim is missing or unsupported shape.
func extractGroups(raw map[string]any, claim string) []string {
	if claim == "" {
		return nil
	}

	v, ok := raw[claim]
	if !ok || v == nil {
		return nil
	}

	switch t := v.(type) {
	case []string:
		return t
	case string:
		return []string{t}
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}

		return out
	}

	return nil
}
