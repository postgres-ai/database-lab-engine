/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// ErrOwnershipVerificationFailed is returned when publication or DDL event-trigger
// ownership fails independent bootstrap verification.
var ErrOwnershipVerificationFailed = errors.New("logical CDC bootstrap ownership verification failed")

// KnownPlatformTriggerOwners lists managed PostgreSQL platform roles that legitimately own
// DDL event triggers independently of the application/admin publication owner (for example,
// AWS RDS diagnostic b2ec9f4d where the publication owner is gate_admin and the event-trigger
// owner is rdsadmin).
var KnownPlatformTriggerOwners = []string{
	"rdsadmin",
	"supabase_admin",
	"cloudsqladmin",
}

// OwnershipVerification summarizes independent verification of the publication owner and
// DDL event-trigger owner during logical CDC bootstrap.
type OwnershipVerification struct {
	Valid                 bool   `json:"valid"`
	PublicationOwner      string `json:"publication_owner"`
	TriggerOwner          string `json:"trigger_owner"`
	SplitOwnership        bool   `json:"split_ownership"`
	MatchedAllowedTrigger bool   `json:"matched_allowed_trigger"`
	Reason                string `json:"reason,omitempty"`
}

// VerifyBootstrapOwnership validates logical replication publication ownership and DDL
// event-trigger ownership INDEPENDENTLY.
//
// On managed PostgreSQL platforms (AWS RDS, Aurora, Supabase, Cloud SQL), the publication
// owner (e.g., gate_admin) and the event-trigger owner (e.g., rdsadmin) are legitimately
// distinct roles. Strict pubOwner == triggerOwner equality causes false refusals on RDS.
//
// Rules:
//   - Both pubOwner and triggerOwner must be non-empty, valid role names (never PUBLIC or blank).
//   - Matching pubOwner == triggerOwner passes directly.
//   - Distinct pubOwner != triggerOwner passes ONLY when triggerOwner is explicitly listed in
//     allowedTriggerOwners (for example, KnownPlatformTriggerOwners); otherwise it fails closed.
func VerifyBootstrapOwnership(
	pubOwner, triggerOwner string,
	allowedTriggerOwners []string,
) (*OwnershipVerification, error) {
	pub := strings.TrimSpace(pubOwner)
	trig := strings.TrimSpace(triggerOwner)

	res := &OwnershipVerification{
		PublicationOwner: pub,
		TriggerOwner:     trig,
	}

	if containsControlOrNewline(pubOwner) || !isValidBootstrapRole(pub) {
		res.Reason = fmt.Sprintf("invalid or empty publication owner %q", pubOwner)

		return res, fmt.Errorf("%w: %s", ErrOwnershipVerificationFailed, res.Reason)
	}

	if containsControlOrNewline(triggerOwner) || !isValidBootstrapRole(trig) {
		res.Reason = fmt.Sprintf("invalid or empty event-trigger owner %q", triggerOwner)

		return res, fmt.Errorf("%w: %s", ErrOwnershipVerificationFailed, res.Reason)
	}

	if pub == trig {
		res.Valid = true
		res.Reason = fmt.Sprintf("publication and event trigger share owner %q", pub)

		return res, nil
	}

	res.SplitOwnership = true

	for _, allowed := range allowedTriggerOwners {
		candidate := strings.TrimSpace(allowed)
		if !isValidBootstrapRole(candidate) {
			continue
		}

		if trig == candidate {
			res.Valid = true
			res.MatchedAllowedTrigger = true
			res.Reason = fmt.Sprintf(
				"split ownership accepted: publication owner %q and configured event-trigger owner %q",
				pub, trig,
			)

			return res, nil
		}
	}

	res.Reason = fmt.Sprintf(
		"untrusted event-trigger owner %q differs from publication owner %q and is not in allowed trigger owners",
		trig, pub,
	)

	return res, fmt.Errorf("%w: %s", ErrOwnershipVerificationFailed, res.Reason)
}

func containsControlOrNewline(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}

	return false
}

func isValidBootstrapRole(role string) bool {
	if role == "" || strings.EqualFold(role, "public") {
		return false
	}

	for _, r := range role {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}

	return true
}
