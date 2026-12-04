package mirror

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/docker/distribution/registry/api/errcode"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.podman.io/common/pkg/retry"
	"go.podman.io/image/v5/copy"
	"go.podman.io/image/v5/docker"
	"go.podman.io/image/v5/signature"
	"go.podman.io/image/v5/types"

	"github.com/openshift/oc-mirror/v2/internal/pkg/consts"
)

func TestIsErrorRetryableUnexpectedEOF(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "bare", err: io.ErrUnexpectedEOF},
		{
			name: "blob reader reconnect",
			err: fmt.Errorf("writing blob: %w",
				fmt.Errorf("happened during read: %w",
					fmt.Errorf("%w (while reconnecting: %v)", io.ErrUnexpectedEOF, io.EOF))),
		},
		{
			name: "http transport",
			err: &url.Error{
				Op:  "Patch",
				URL: "http://127.0.0.1:55000/v2/odf4/odf-rhel9-operator/blobs/uploads/example",
				Err: &net.OpError{
					Op:  "readfrom",
					Net: "tcp",
					Err: fmt.Errorf("happened during read: %w",
						fmt.Errorf("%w (while reconnecting: %v)", io.ErrUnexpectedEOF, io.EOF)),
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.True(t, IsErrorRetryable(tt.err))
		})
	}
	assert.False(t, IsErrorRetryable(io.EOF), "a clean EOF is not a truncated stream")
}

func TestIsErrorRetryableTransientDNS(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		retryable bool
	}{
		{
			name:      "SERVFAIL",
			err:       &net.DNSError{Err: "server misbehaving", Name: "registry.redhat.io", Server: "192.168.125.21:53", IsTemporary: true},
			retryable: true,
		},
		{
			name:      "DNS timeout",
			err:       &net.DNSError{Err: "i/o timeout", Name: "cdn01.quay.io", IsTimeout: true},
			retryable: true,
		},
		{
			name: "wrapped SERVFAIL",
			err: fmt.Errorf("reading signatures: %w", &net.OpError{
				Op:  "dial",
				Net: "tcp",
				Err: &net.DNSError{Err: "server misbehaving", Name: "cdn01.quay.io", IsTemporary: true},
			}),
			retryable: true,
		},
		{
			name:      "NXDOMAIN",
			err:       &net.DNSError{Err: "no such host", Name: "registry.example.com", IsNotFound: true},
			retryable: false,
		},
		{
			name:      "DNS error without temporary flag",
			err:       &net.DNSError{Err: "server misbehaving", Name: "registry.example.com"},
			retryable: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.retryable, IsErrorRetryable(tt.err))
		})
	}
}

func TestRetryOptionsFromUnauthorizedCap(t *testing.T) {
	blob401 := fmt.Errorf("writing blob: %w", errcode.Error{
		Code:    errcode.ErrorCodeUnauthorized,
		Message: "unauthorized: access to the requested resource is not authorized",
	})
	creds := docker.ErrUnauthorizedForCredentials{Err: errcode.Error{
		Code:    errcode.ErrorCodeUnauthorized,
		Message: "Username not found",
	}}

	ro := retryOptionsFrom(&CopyOptions{RetryOpts: &retry.Options{MaxRetry: 20}})
	require.NotNil(t, ro.IsErrorRetryable)
	assert.True(t, ro.IsErrorRetryable(blob401))
	assert.True(t, ro.IsErrorRetryable(blob401))
	assert.False(t, ro.IsErrorRetryable(blob401), "the default path stops after two 401 retries")
	assert.False(t, ro.IsErrorRetryable(creds))
	assert.False(t, ro.IsErrorRetryable(fmt.Errorf("trying to reuse blob: %w", creds)))
	assert.False(t, ro.IsErrorRetryable(errcode.Error{Code: errcode.ErrorCodeDenied, Message: "denied"}))

	// A second image gets its own cap.
	other := retryOptionsFrom(&CopyOptions{RetryOpts: &retry.Options{MaxRetry: 20}})
	assert.True(t, other.IsErrorRetryable(blob401))
}

func TestTransientHTTP500UsesTheRetryBudget(t *testing.T) {
	http500 := docker.UnexpectedHTTPStatusError{StatusCode: http.StatusInternalServerError}

	// No --retry-times: the built-in budget of 5, and a 500 is retryable.
	deflt := retryOptionsFrom(&CopyOptions{RetryOpts: &retry.Options{MaxRetry: 5}})
	assert.Equal(t, 5, deflt.MaxRetry)
	assert.True(t, deflt.IsErrorRetryable(http500))
	assert.True(t, IsErrorRetryable(http500))

	// --retry-times=20: that integer is the budget, including for a 500.
	explicit := retryOptionsFrom(&CopyOptions{
		RetryOpts:      &retry.Options{MaxRetry: 20},
		RetryAllErrors: true,
	})
	assert.Equal(t, 20, explicit.MaxRetry)
	assert.True(t, explicit.IsErrorRetryable(http500))
}

func TestRetryOptionsFromExplicitRetryTimes(t *testing.T) {
	shared := &retry.Options{MaxRetry: 20}
	ro := retryOptionsFrom(&CopyOptions{RetryOpts: shared, RetryAllErrors: true})
	require.NotNil(t, ro.IsErrorRetryable)
	assert.NotSame(t, shared, ro)
	assert.Nil(t, shared.IsErrorRetryable, "opts.RetryOpts is shared across images and must not be mutated")

	creds := docker.ErrUnauthorizedForCredentials{Err: errcode.Error{
		Code:    errcode.ErrorCodeUnauthorized,
		Message: "Username not found",
	}}
	assert.True(t, ro.IsErrorRetryable(fmt.Errorf("trying to reuse blob: %w", creds)))
	assert.True(t, ro.IsErrorRetryable(fmt.Errorf("writing blob: %w", io.ErrUnexpectedEOF)))
	assert.True(t, ro.IsErrorRetryable(&net.DNSError{Err: "no such host", Name: "registry.example.com", IsNotFound: true}))
	assert.False(t, ro.IsErrorRetryable(context.Canceled))
	assert.False(t, ro.IsErrorRetryable(nil))

	// The default path still classifies. Raising MaxRetry alone does not.
	classified := retryOptionsFrom(&CopyOptions{RetryOpts: &retry.Options{MaxRetry: 20}})
	assert.False(t, classified.IsErrorRetryable(fmt.Errorf("trying to reuse blob: %w", creds)))
	assert.True(t, classified.IsErrorRetryable(fmt.Errorf("writing blob: %w", io.ErrUnexpectedEOF)))
}

func TestMirrorCopyRetriesWithFreshAttemptTimeout(t *testing.T) {
	global := &GlobalOptions{SecurePolicy: false}
	_, sharedOpts := SharedImageFlags()
	_, deprecatedTLSVerifyOpt := DeprecatedTLSVerifyFlags()
	_, srcOpts := ImageSrcFlags(global, sharedOpts, deprecatedTLSVerifyOpt, "src-", "screds")
	_, destOpts := ImageDestFlags(global, sharedOpts, deprecatedTLSVerifyOpt, "dest-", "dcreds")
	_, retryOpts := RetryFlags()
	retryOpts.MaxRetry = 1
	retryOpts.Delay = time.Millisecond

	opts := CopyOptions{
		Global:              global,
		DeprecatedTLSVerify: deprecatedTLSVerifyOpt,
		SrcImage:            srcOpts,
		DestImage:           destOpts,
		RetryOpts:           retryOpts,
		Destination:         "oci:test",
		Mode:                MirrorToDisk,
		MultiArch:           "all",
		Format:              "oci",
		AttemptTimeout:      25 * time.Millisecond,
	}

	mm := &mockMirrorCopyTimeoutOnce{}
	m := New(mm, &mockMirrorDelete{})
	err := m.Run(context.Background(), consts.DockerProtocol+"localhost.localdomain:5000/test", "oci:test", "copy", &opts)
	require.NoError(t, err)
	assert.Equal(t, 2, mm.attempts, "the copy should retry once with a fresh attempt context")
}

type mockMirrorCopyTimeoutOnce struct {
	attempts int
}

func (o *mockMirrorCopyTimeoutOnce) CopyImage(ctx context.Context, _ *signature.PolicyContext, _, _ types.ImageReference, _ *copy.Options) ([]byte, error) {
	o.attempts++
	if _, ok := ctx.Deadline(); !ok {
		return nil, fmt.Errorf("attempt context has no deadline")
	}
	if o.attempts == 1 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return []byte("test"), nil
}
