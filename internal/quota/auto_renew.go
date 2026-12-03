package quota

import "strings"

// AutoRenew derives a subscription's renewal state from the vendor's
// Stripe-style status and cancel-at-period-end flag. Only clear evidence yields
// true or false: an explicit cancellation is false, and active/trialing with a
// false flag is true. Anything else, including an unrecognized or missing
// status or flag, is unknown (nil) rather than an implicit renewal.
func AutoRenew(status string, cancelAtPeriodEnd *bool) *bool {
	if cancelAtPeriodEnd != nil && *cancelAtPeriodEnd {
		return ptr(false)
	}
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "canceled", "cancelled":
		return ptr(false)
	case "active", "trialing":
		if cancelAtPeriodEnd != nil && !*cancelAtPeriodEnd {
			return ptr(true)
		}
	}
	return nil
}
