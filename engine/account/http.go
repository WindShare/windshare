package account

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/windshare/windshare/core/serviceauthority"
)

// The HTTP status is part of the wire contract. Only recognized pairs can
// trigger recovery actions or change the local account state.
var authorityFaults = map[string]struct {
	status int
	code   FailureCode
}{
	"invalid":                    {http.StatusBadRequest, FailureInvalidInput},
	"invalid_nickname":           {http.StatusBadRequest, FailureInvalidNickname},
	"invalid_email":              {http.StatusBadRequest, FailureInvalidEmail},
	"unsupported_email":          {http.StatusBadRequest, FailureUnsupportedEmail},
	"email_code_incorrect":       {http.StatusBadRequest, FailureEmailCodeIncorrect},
	"email_code_rejected":        {http.StatusBadRequest, FailureEmailCodeRejected},
	"denied":                     {http.StatusForbidden, FailureDenied},
	"verification":               {http.StatusPreconditionRequired, FailureServiceResponse},
	"rate_limited":               {http.StatusTooManyRequests, FailureRateLimited},
	"nickname_cooldown":          {http.StatusTooManyRequests, FailureNicknameCooldown},
	"email_delivery_unavailable": {http.StatusServiceUnavailable, FailureEmailDeliveryUnavailable},
}

// Keep the original cause available to errors.As, while snapshots and logs
// that stringify a request failure get no host, proxy or URL.
type requestFailure struct{ cause error }

func (failure *requestFailure) Unwrap() error { return failure.cause }
func (failure *requestFailure) Error() string {
	if issue := describeConnectionIssue(failure.cause); issue != "" {
		return "account request failed: " + string(issue)
	}
	return "account request failed"
}

// HTTPStatusError keeps the status useful without including response bodies or URLs.
type HTTPStatusError int

func (status HTTPStatusError) Error() string { return fmt.Sprintf("authority HTTP %d", status) }

func (service *Service) call(ctx context.Context, route, bearer string, input, output any) error {
	return service.callWithTimeout(ctx, route, bearer, input, output, RequestTimeout)
}

func (service *Service) callWithTimeout(ctx context.Context, route, bearer string, input, output any, timeout time.Duration) error {
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}
	requestContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestContext, http.MethodPost,
		strings.TrimRight(service.config.URL, "/")+route, bytes.NewReader(data))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	if err := requestContext.Err(); err != nil {
		return err
	}
	response, err := service.config.Client.Do(request)
	if err != nil {
		failed := &requestFailure{cause: err}
		switch describeConnectionIssue(err) {
		case ConnectionDNS, ConnectionProxy, ConnectionTLS, ConnectionRefused:
			return failed
		default:
			return Unconfirmed.failure(failed)
		}
	}
	defer response.Body.Close()
	data, err = io.ReadAll(io.LimitReader(response.Body, serviceauthority.MaximumResponseBytes+1))
	if err != nil {
		return Unconfirmed.failure(&requestFailure{cause: err})
	}
	if len(data) > serviceauthority.MaximumResponseBytes {
		return Unconfirmed.failure(serviceauthority.ErrFormat)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var failure fault
		if json.Unmarshal(data, &failure) == nil {
			if spec, known := authorityFaults[failure.Kind]; known && spec.status == response.StatusCode {
				return Rejected.failure(&failure)
			}
		}
		return Unconfirmed.failure(HTTPStatusError(response.StatusCode))
	}
	if err := json.Unmarshal(data, output); err != nil {
		return Unconfirmed.failure(fmt.Errorf("%w: %w", serviceauthority.ErrFormat, err))
	}
	return nil
}
