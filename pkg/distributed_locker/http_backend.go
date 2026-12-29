package distributed_locker

import (
	"context"
	"fmt"
	"net/http"

	"github.com/werf/lockgate"
	"github.com/werf/lockgate/pkg/util"
)

type HttpBackend struct {
	URLEndpoint string
	HttpClient  *http.Client
}

func NewHttpBackend(urlEndpoint string) *HttpBackend {
	return &HttpBackend{
		URLEndpoint: urlEndpoint,
		HttpClient:  &http.Client{},
	}
}

func (backend *HttpBackend) Acquire(ctx context.Context, lockName string, opts AcquireOptions) (lockgate.LockHandle, error) {
	request := AcquireRequest{
		LockName: lockName,
		Opts:     opts,
	}
	var response AcquireResponse

	if err := util.PerformHttpPost(ctx, backend.HttpClient, fmt.Sprintf("%s/%s", backend.URLEndpoint, "acquire"), request, &response); err != nil {
		return lockgate.LockHandle{}, err
	}
	return response.LockHandle, response.Err.Error
}

func (backend *HttpBackend) RenewLease(ctx context.Context, handle lockgate.LockHandle) error {
	request := RenewLeaseRequest{LockHandle: handle}
	var response RenewLeaseResponse

	if err := util.PerformHttpPost(ctx, backend.HttpClient, fmt.Sprintf("%s/%s", backend.URLEndpoint, "renew-lease"), request, &response); err != nil {
		return err
	}
	return response.Err.Error
}

func (backend *HttpBackend) Release(ctx context.Context, handle lockgate.LockHandle) error {
	request := ReleaseRequest{LockHandle: handle}
	var response ReleaseResponse

	if err := util.PerformHttpPost(ctx, backend.HttpClient, fmt.Sprintf("%s/%s", backend.URLEndpoint, "release"), request, &response); err != nil {
		return err
	}
	return response.Err.Error
}
