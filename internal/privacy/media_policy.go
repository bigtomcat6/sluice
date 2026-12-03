package privacy

import (
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
)

// authorizeRequestMedia decides whether one final request body may carry opaque
// media. The frozen policy is the only permission source: the request body,
// provider exemption and Enabled flag cannot grant it. A body with no admitted
// media returns false and nil, so ordinary text privacy is unchanged.
//
// The inspector and validator own the exact protocol slots and do not expose
// media values. Any inspection failure fails closed as an invalid request; a
// permitted body returns true so Prepared can exclude its payload from the
// journal.
func authorizeRequestMedia(p Policy, id protocol.ID, body []byte) (bool, error) {
	return authorizeRequestMediaWithin(p, id, body, requestbudget.DefaultHardCap)
}

// authorizeRequestMediaWithin is authorizeRequestMedia for a body admitted up to
// limit decoded bytes. The protocol inspector keeps its fixed structural scan
// budgets; only the document size bound follows the request.
func authorizeRequestMediaWithin(p Policy, id protocol.ID, body []byte, limit int64) (bool, error) {
	media, _, err := inspectRequestPrivacy(p, id, body, limit)
	return media, err
}

func inspectRequestPrivacy(p Policy, id protocol.ID, body []byte, limit int64) (media, sealedReasoning bool, err error) {
	return inspectRequestPrivacyCached(nil, p, id, body, limit)
}

// inspectRequestPrivacyCached is inspectRequestPrivacy with an optional
// request-local protocol audit memo. A hit requires the exact final body,
// protocol and effective limit, so a rewritten or differently bounded body does
// not reuse another stage's verdict. The permission below still uses this
// request's frozen policy; only the structural count is shared.
func inspectRequestPrivacyCached(cache *protocol.RequestAuditCache, p Policy, id protocol.ID, body []byte, limit int64) (media, sealedReasoning bool, err error) {
	if p.data == nil {
		return false, false, unavailableError()
	}
	summary, sealedReasoning, err := cache.InspectPrivacy(id, body, limit)
	if err != nil {
		return false, false, invalidError()
	}
	media = summary.Images != 0 || summary.Documents != 0 || summary.Audio != 0 || summary.Video != 0
	if media && !p.data.settings.AllowOpaqueMedia {
		return false, false, blockedError()
	}
	return media, sealedReasoning, nil
}

// AuthorizeRequestMedia applies the same frozen-policy permission to a final
// body for a caller that bypasses the masking pipeline. It returns whether the
// body carries admitted media; a body without media is (false, nil), and a
// denied or uninspectable body returns a fixed *Error.
func (p Policy) AuthorizeRequestMedia(id protocol.ID, body []byte) (bool, error) {
	return authorizeRequestMedia(p, id, body)
}

// AuthorizeRequestMediaWithin is AuthorizeRequestMedia for a final body admitted
// up to limit decoded bytes by a caller that bypasses the masking pipeline.
func (p Policy) AuthorizeRequestMediaWithin(id protocol.ID, body []byte, limit int64) (bool, error) {
	return authorizeRequestMediaWithin(p, id, body, limit)
}

// AuthorizeRequestMediaWithinCache rechecks the frozen policy while reusing an
// exact-body structural inspection, if present.
func (p Policy) AuthorizeRequestMediaWithinCache(cache *protocol.RequestAuditCache, id protocol.ID, body []byte, limit int64) (bool, error) {
	media, _, err := inspectRequestPrivacyCached(cache, p, id, body, limit)
	return media, err
}
