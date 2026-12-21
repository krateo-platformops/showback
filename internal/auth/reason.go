package auth

import "errors"

// Reason says WHY a request was refused, as one value of a small fixed set that is safe to log and to count: it names a branch of the
// code, never anything taken from the request (no token, no subject, no claim, no group, no user name). The status code and the response
// body of a refusal do not depend on it.
type Reason string

// The reasons of a refusal. A 401 is one of the first group (the token is missing or does not verify); a 403 is one of the second (the
// caller is known, and is not allowed this).
const (
	// 401: no token, or one that does not verify.
	ReasonNoToken           Reason = "no_token"            // no Authorization Bearer header
	ReasonTokenRejected     Reason = "token_rejected"      // the cluster's TokenReview did not authenticate the token for this audience
	ReasonNotConfigured     Reason = "jwt_not_configured"  // reads across tenants need auth.jwt and auth.adminGroups, and they are unset
	ReasonMalformed         Reason = "malformed_token"     // not a compact JWT, not base64url, an unreadable header or claims
	ReasonAlgNotAllowed     Reason = "alg_not_allowed"     // an algorithm that is not configured (never "none", never HS*)
	ReasonKeySetUnavailable Reason = "key_set_unavailable" // the issuer's key set could not be fetched and none is cached
	ReasonUnknownKey        Reason = "unknown_key"         // the token names a key the issuer's key set does not hold
	ReasonBadSignature      Reason = "bad_signature"       // the signature does not verify
	ReasonWrongIssuer       Reason = "wrong_issuer"        // iss is not the configured issuer
	ReasonWrongAudience     Reason = "wrong_audience"      // aud does not include the configured audience
	ReasonNoExpiry          Reason = "no_expiry"           // the token carries no exp
	ReasonExpired           Reason = "expired"             // past exp (and the leeway)
	ReasonNotYetValid       Reason = "not_yet_valid"       // before nbf (less the leeway)
	// 403: a verified caller that may not do this.
	ReasonNotAdminGroup      Reason = "not_admin_group"      // a person, in none of the admin groups
	ReasonNotAPerson         Reason = "not_a_person"         // the principal claim is not the required one (a service, an agent, a controller, none)
	ReasonDelegated          Reason = "delegated"            // the token carries an act claim: someone acts on the subject's behalf
	ReasonNotAdminWriter     Reason = "not_admin_writer"     // an authenticated writer that is not an admin writer
	ReasonNotReader          Reason = "not_reader"           // an authenticated user that is not a reader
	ReasonMetricNotReadable  Reason = "metric_not_readable"  // a reader that may not sum this metric
	ReasonSourceNotPermitted Reason = "source_not_permitted" // a writer that may not write this source
)

// Reasons is every value, in the order above: the closed set a metric label or a test ranges over.
var Reasons = []Reason{
	ReasonNoToken, ReasonTokenRejected, ReasonNotConfigured, ReasonMalformed, ReasonAlgNotAllowed, ReasonKeySetUnavailable, ReasonUnknownKey,
	ReasonBadSignature, ReasonWrongIssuer, ReasonWrongAudience, ReasonNoExpiry, ReasonExpired, ReasonNotYetValid,
	ReasonNotAdminGroup, ReasonNotAPerson, ReasonDelegated, ReasonNotAdminWriter, ReasonNotReader, ReasonMetricNotReadable, ReasonSourceNotPermitted,
}

// refusal is an error that carries its Reason, and matches the sentinel (ErrInvalidJWT, ErrForbidden) it stands for, with the same text it
// always had.
type refusal struct {
	reason   Reason
	sentinel error
	msg      string
}

func (r *refusal) Error() string        { return r.msg }
func (r *refusal) Is(target error) bool { return target == r.sentinel }
func (r *refusal) Unwrap() error        { return r.sentinel }

// ReasonOf returns the Reason an error from Verify or VerifyAdmin carries, or "" for an error that carries none.
func ReasonOf(err error) Reason {
	var r *refusal
	if errors.As(err, &r) {
		return r.reason
	}
	return ""
}
