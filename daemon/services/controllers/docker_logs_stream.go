package controllers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
)

const containerInspectTimeout = 15 * time.Second

// ErrContainerNotFound is returned when a Docker container cannot be found.
var ErrContainerNotFound = errors.New("container not found")

// ContainerLogStreamOptions configures live Docker container log streaming.
type ContainerLogStreamOptions struct {
	Tail       int
	Since      string
	Timestamps bool
}

// ContainerLogStream represents an open Docker container follow log stream.
// Call Close when finished to release both the HTTP log stream and the
// underlying Docker SDK client.
type ContainerLogStream struct {
	ContainerID   string
	ContainerName string
	TTY           bool
	Reader        io.ReadCloser

	closeFn   func() error
	closeOnce sync.Once
	closeErr  error
}

// Close closes the underlying log reader and Docker client. It is safe to call
// concurrently or multiple times.
func (s *ContainerLogStream) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		var readerErr error
		if s.Reader != nil {
			readerErr = s.Reader.Close()
		}
		var extraErr error
		if s.closeFn != nil {
			extraErr = s.closeFn()
		}
		s.closeErr = errors.Join(readerErr, extraErr)
	})
	return s.closeErr
}

// ContainerLogStream inspects the target container to detect TTY mode and
// verify existence, then opens a follow log stream via the Docker SDK.
// The caller must call Close() on the returned ContainerLogStream.
func (dc *DockerController) ContainerLogStream(
	ctx context.Context,
	containerRef string,
	opts ContainerLogStreamOptions,
) (*ContainerLogStream, error) {
	if err := lib.ValidateContainerRef(containerRef); err != nil {
		return nil, fmt.Errorf("invalid container reference: %w", err)
	}
	if opts.Tail < 0 {
		return nil, fmt.Errorf("invalid tail line count: must be >= 0")
	}

	if ctx == nil {
		ctx = context.Background()
	}

	dockerClient := dc.client
	ownsClient := false
	if dockerClient == nil {
		var err error
		dockerClient, err = client.New(client.FromEnv, client.WithAPIVersionNegotiation()) //nolint:staticcheck,govet // SA1019: Updating to new API in future version
		if err != nil {
			return nil, fmt.Errorf("failed to create Docker client: %w", err)
		}
		ownsClient = true
	}
	cleanupClient := func() {
		if ownsClient && dockerClient != nil {
			_ = dockerClient.Close()
		}
	}

	inspectCtx, cancelInspect := context.WithTimeout(ctx, containerInspectTimeout)
	defer cancelInspect()

	inspectResult, err := dockerClient.ContainerInspect(inspectCtx, containerRef, client.ContainerInspectOptions{})
	if err != nil {
		cleanupClient()
		if errdefs.IsNotFound(err) {
			return nil, fmt.Errorf("%w: %s: %w", ErrContainerNotFound, containerRef, err)
		}
		return nil, fmt.Errorf("failed to inspect container %s: %w", containerRef, err)
	}

	containerInfo := inspectResult.Container
	containerName := strings.TrimPrefix(containerInfo.Name, "/")
	isTTY := containerInfo.Config != nil && containerInfo.Config.Tty

	logOptions := client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     true,
		Tail:       strconv.Itoa(opts.Tail),
		Timestamps: opts.Timestamps,
	}
	if opts.Since != "" {
		logOptions.Since = opts.Since
	}

	reader, err := dockerClient.ContainerLogs(ctx, containerInfo.ID, logOptions)
	if err != nil {
		cleanupClient()
		if errdefs.IsNotFound(err) {
			return nil, fmt.Errorf("%w: %s: %w", ErrContainerNotFound, containerRef, err)
		}
		return nil, fmt.Errorf("failed to open log stream for container %s: %w", containerRef, err)
	}

	var closeFn func() error
	if ownsClient {
		closeFn = dockerClient.Close
	}

	return &ContainerLogStream{
		ContainerID:   shortID(containerInfo.ID),
		ContainerName: containerName,
		TTY:           isTTY,
		Reader:        reader,
		closeFn:       closeFn,
	}, nil
}
