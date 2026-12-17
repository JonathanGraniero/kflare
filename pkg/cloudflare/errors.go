/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

// Package cloudflare provides a thin wrapper around cloudflare-go v7, and
// shared error classification utilities for kflare controllers.
package cloudflare

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/cloudflare/cloudflare-go/v7/kv"
)

// v7Error is the error cloudflare-go v7 returns for every response with an
// error status. v7 documents it as cloudflare.Error, and every v7 package
// re-exports it as Error; kv's is used here because kflare does not import
// v7's root package (see Client.V7Options).
type v7Error = kv.Error

// IsTerminalError reports whether retrying err cannot help: a 4xx other than
// 429, such as an invalid token, a missing permission or a malformed request.
// Rate limits, 5xx and network failures are retryable. A 404 is terminal for
// a known object; callers that can recreate one check IsNotFound first.
func IsTerminalError(err error) bool {
	v7Err, ok := asV7Error(err)
	return ok && v7Err.StatusCode >= 400 && v7Err.StatusCode < 500 &&
		v7Err.StatusCode != http.StatusTooManyRequests
}

// IsNotFound reports whether err is a Cloudflare 404.
func IsNotFound(err error) bool {
	v7Err, ok := asV7Error(err)
	return ok && v7Err.StatusCode == http.StatusNotFound
}

// IsRateLimit returns true if err is a Cloudflare 429 rate-limit response, or
// a call kflare did not send because of its token's rate limit. A rate limit
// says nothing about the resource being reconciled, so controllers wait for
// it rather than report a failure.
func IsRateLimit(err error) bool {
	var limited *rateLimitedError
	if errors.As(err, &limited) {
		return true
	}
	v7Err, ok := asV7Error(err)
	return ok && v7Err.StatusCode == http.StatusTooManyRequests
}

// HasErrorCode returns true if err is a Cloudflare 4xx (any client error other
// than 401, 403, 404 and 429) whose response carries code
// among its error codes. Controllers use it to tell apart specific rejections
// that share an HTTP status, for example an R2 bucket that is not empty
// (409, code 10008).
func HasErrorCode(err error, code int) bool {
	v7Err, ok := asV7Error(err)
	if !ok || !isRequestErrorStatus(v7Err.StatusCode) {
		return false
	}
	for _, e := range v7Err.Errors {
		if e.Code == int64(code) {
			return true
		}
	}
	return false
}

// asV7Error returns the cloudflare-go v7 API error in err's chain, if there is
// one.
func asV7Error(err error) (*v7Error, bool) {
	var v7Err *v7Error
	ok := errors.As(err, &v7Err)
	return v7Err, ok
}

// ErrorMessage returns what a condition says about err. For an API error from
// cloudflare-go v7, that is Cloudflare's messages with their codes
// ("namespace not found (10013)"), rather than v7's request line
// and raw response body. Any other error reads as it is.
func ErrorMessage(err error) string {
	v7Err, ok := asV7Error(err)
	if !ok {
		return err.Error()
	}
	messages := make([]string, 0, len(v7Err.Errors))
	for _, e := range v7Err.Errors {
		message := strings.TrimSpace(e.Message)
		if e.Code != 0 {
			message = strings.TrimSpace(fmt.Sprintf("%s (%d)", message, e.Code))
		}
		if message != "" {
			messages = append(messages, message)
		}
	}
	if len(messages) == 0 {
		return fmt.Sprintf("HTTP %d %s", v7Err.StatusCode, http.StatusText(v7Err.StatusCode))
	}
	return strings.Join(messages, ", ")
}

// RayID returns the ID Cloudflare gave the response behind err, its cf-ray
// header, which Cloudflare support asks for, or "" if err has none, as for a
// request that got no response.
func RayID(err error) string {
	v7Err, ok := asV7Error(err)
	if !ok || v7Err.Response == nil {
		return ""
	}
	return v7Err.Response.Header.Get("Cf-Ray")
}

// isRequestErrorStatus reports whether status is a client error other than
// 401, 403, 404 and 429.
func isRequestErrorStatus(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests:
		return false
	}
	return status >= 400 && status < 500
}
