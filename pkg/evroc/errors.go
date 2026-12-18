// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 evroc

package evroc

import (
	"errors"

	evroc "github.com/evroc-oss/evroc-go-sdk"
)

// gatewayNotFoundReason is what the API gateway sends with a 404 when it cannot
// route a request or the caller lacks access. Resource APIs use other reasons.
const gatewayNotFoundReason = "Not Found"

func isGatewayNotFound(err error) bool {
	var apiErr *evroc.APIError
	return errors.As(err, &apiErr) && apiErr.Reason == gatewayNotFoundReason
}

// isNotFound reports whether err means that a resource does not exist. A 404
// from the API gateway does not count, because the resource may still be there.
func isNotFound(err error) bool {
	return errors.Is(err, evroc.ErrNotFound) && !isGatewayNotFound(err)
}

// isAccessDenied reports whether the caller may not see a resource. The API
// gateway answers a denied read with a 404.
func isAccessDenied(err error) bool {
	return errors.Is(err, evroc.ErrForbidden) || isGatewayNotFound(err)
}
