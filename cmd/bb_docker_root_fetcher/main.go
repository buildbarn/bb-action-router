package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/buildbarn/bb-action-router/pkg/actionrouter"
	"github.com/buildbarn/bb-action-router/pkg/blobstore"
	"github.com/buildbarn/bb-action-router/pkg/docker"
	"github.com/buildbarn/bb-action-router/pkg/ephemeralcas"
	"github.com/buildbarn/bb-action-router/pkg/fetcher"
	"github.com/buildbarn/bb-action-router/pkg/logging"
	"github.com/buildbarn/bb-action-router/pkg/proto/configuration/docker_root_fetcher"

	remoteexecution "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/buildbarn/bb-remote-execution/pkg/builder"
	"github.com/buildbarn/bb-remote-execution/pkg/cas"
	blobstore_configuration "github.com/buildbarn/bb-storage/pkg/blobstore/configuration"
	bb_cas "github.com/buildbarn/bb-storage/pkg/cas"
	bb_digest "github.com/buildbarn/bb-storage/pkg/digest"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/global"
	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/google/go-containerregistry/pkg/name"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"golang.org/x/sync/semaphore"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type connectionHandler struct {
	server  *fetcher.Server
	metrics *fetcher.Metrics
}

func listenUnixSocket(socketPath string) (net.Listener, error) {
	_ = os.Remove(socketPath)
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, util.StatusWrapf(err, "Failed to listen on %s", socketPath)
	}
	if err := os.Chmod(socketPath, 0o660); err != nil {
		listener.Close()
		_ = os.Remove(socketPath)
		return nil, util.StatusWrapf(err, "Failed to set permissions on %s", socketPath)
	}
	return listener, nil
}

func (h *connectionHandler) handleConnection(ctx context.Context, conn net.Conn) {
	defer conn.Close()

	fmt.Fprintf(conn, "HI\n")

	reader := bufio.NewReader(conn)
	line, err := reader.ReadString('\n')
	if err != nil {
		slog.Error("Error reading from connection", "err", err)
		return
	}
	line = strings.TrimSpace(line)

	parts := strings.SplitN(line, " ", 2)
	if len(parts) != 2 || parts[0] != "ACQUIRE" {
		fmt.Fprintf(conn, "ERROR invalid request: %s\n", line)
		return
	}
	imageRef := parts[1]

	slog.Debug("ACQUIRE", "image", imageRef)

	start := time.Now()
	path, release, err := h.server.Acquire(ctx, imageRef)
	h.metrics.AcquireDuration.Record(h.metrics.Ctx, time.Since(start).Seconds())

	if err != nil {
		slog.Error("ACQUIRE failed", "image", imageRef, "err", err)
		fmt.Fprintf(conn, "ERROR %v\n", err)
		return
	}
	defer release()

	slog.Debug("ACQUIRE OK", "image", imageRef, "path", path)
	fmt.Fprintf(conn, "OK %s\n", path)

	// Block until the client closes the connection. The helper keeps the
	// socket open for the lifetime of the action, so EOF means the action
	// has exited and we can release the root.
	buf := make([]byte, 1)
	_, _ = conn.Read(buf)

	slog.Debug("Connection closed — releasing root", "image", imageRef)
}

// materializer pulls a docker image into a per-call ephemeral CAS, then
// materializes the resulting tree into a directory under rootsDir. The
// ephemeral CAS is removed once materialization completes (success or
// failure), leaving only the materialized root on disk.
type materializer struct {
	rootsDir string
	// openDirLimit is retained for configuration compatibility, but is
	// currently unused: the naive build directory used to materialize
	// trees does not expose an open-directory limit.
	openDirLimit     uint32
	fetchParallelism uint32
	maxMessageSize   int
	digestFunction   bb_digest.Function
	puller           *docker.ImagePuller
	buildUser        blobstore.UnixUser
	metrics          *fetcher.Metrics
}

func (m *materializer) Materialize(ctx context.Context, imageRef string) (string, error) {
	st := "success"
	path, err := m.materialize(ctx, imageRef)
	if err != nil {
		st = "error"
	}
	m.metrics.ImagePullCount.Add(m.metrics.Ctx, 1, metric.WithAttributes(
		attribute.String("image", imageRef),
		attribute.String("status", st),
	))
	return path, err
}

// rootFetcher bundles the CAS fetchers used to materialize an image
// tree (rooted at a Directory digest) into a local directory via a
// naive build directory.
type rootFetcher struct {
	directoryFetcher cas.DirectoryFetcher
	fileFetcher      cas.FileFetcher
	semaphore        *semaphore.Weighted
}

func (m *materializer) newRootFetcher(blobAccess blobstore_configuration.ContentAddressableStorageInfo) *rootFetcher {
	return &rootFetcher{
		directoryFetcher: cas.NewCASDirectoryFetcher(
			bb_cas.NewMessageReader[remoteexecution.Directory](blobAccess.ReadInfo, m.maxMessageSize),
			bb_cas.NewStorageBackedStreamReader(blobAccess.ReadInfo),
			int64(m.maxMessageSize),
			0,
		),
		fileFetcher: cas.NewCASFileFetcher(blobAccess.ReadInfo),
		semaphore:   semaphore.NewWeighted(int64(m.fetchParallelism)),
	}
}

func (m *materializer) materialize(ctx context.Context, imageRef string) (string, error) {
	start := time.Now()

	ephemeralCasDir, err := os.MkdirTemp(m.rootsDir, ".tmp-blobs-")
	if err != nil {
		return "", fmt.Errorf("create ephemeral blob dir: %w", err)
	}
	defer os.RemoveAll(ephemeralCasDir)

	blobAccess := ephemeralcas.New(ephemeralCasDir).CAS()
	uploader := actionrouter.NewImageToCasUploader(m.puller, blobAccess, m.buildUser)
	rootDigest, err := uploader.UploadImageToCAS(ctx, imageRef, m.digestFunction)
	if err != nil {
		return "", fmt.Errorf("upload image to ephemeral CAS: %w", err)
	}

	rootBBDigest, err := m.digestFunction.NewDigestFromProto(rootDigest)
	if err != nil {
		return "", fmt.Errorf("parse root digest: %w", err)
	}

	fetchCoordinator := m.newRootFetcher(blobAccess)

	inProgressRoot, err := m.buildRoot(ctx, fetchCoordinator, rootBBDigest)
	if err != nil {
		return "", err
	}

	// Derive the name of the directory where we store the image from the ref.
	if err := docker.ValidateImageReferenceIsShaDigest(imageRef); err != nil {
		return "", fmt.Errorf("invalid image ref: %s", imageRef)
	}
	ref, err := name.NewDigest(imageRef)
	if err != nil {
		return "", fmt.Errorf("invalid image ref %q: %w", imageRef, err)
	}
	finalPath := filepath.Join(m.rootsDir, strings.TrimPrefix(ref.DigestStr(), "sha256:"))
	if err := os.Rename(inProgressRoot, finalPath); err != nil {
		os.RemoveAll(inProgressRoot)
		return "", fmt.Errorf("rename to final path: %w", err)
	}

	m.metrics.ImagePrepDuration.Record(m.metrics.Ctx, time.Since(start).Seconds())
	return finalPath, nil
}

// buildRoot creates a fresh tempdir under rootsDir, populates it with the
// tree rooted at `rootDigest`, and returns its path. The tempdir is
// removed if anything goes wrong; on success the caller owns it (and is
// responsible for renaming it into place).
func (m *materializer) buildRoot(ctx context.Context, fetchCoordinator *rootFetcher, rootDigest bb_digest.Digest) (string, error) {
	inProgressRoot, err := os.MkdirTemp(m.rootsDir, ".tmp-root-")
	if err != nil {
		return "", fmt.Errorf("create in-progress root dir: %w", err)
	}
	if err := os.Chmod(inProgressRoot, 0o755); err != nil {
		os.RemoveAll(inProgressRoot)
		return "", fmt.Errorf("chmod in-progress root dir: %w", err)
	}
	if err := m.populateRoot(ctx, inProgressRoot, fetchCoordinator, rootDigest); err != nil {
		os.RemoveAll(inProgressRoot)
		return "", err
	}
	return inProgressRoot, nil
}

// populateRoot fetches the tree at `rootDigest` into `dirPath` and ensures
// the mount points required by the chroot helper exist.
func (materializer) populateRoot(ctx context.Context, dirPath string, fetchCoordinator *rootFetcher, rootDigest bb_digest.Digest) error {
	dir, err := filesystem.NewLocalDirectory(path.LocalFormat.NewParser(dirPath))
	if err != nil {
		return fmt.Errorf("open in-progress root dir: %w", err)
	}
	defer dir.Close()

	// Materialize the tree rooted at rootDigest into dir. The naive build
	// directory recursively loads all directories from the CAS and copies
	// their files in, bounded by fetchCoordinator.semaphore. Errors are
	// returned synchronously, so the no-op monitor and DefaultErrorLogger
	// are not load-bearing here.
	buildDir := builder.NewNaiveBuildDirectory(
		dir,
		fetchCoordinator.directoryFetcher,
		fetchCoordinator.fileFetcher,
		fetchCoordinator.semaphore,
		nil,
	)
	if err := buildDir.MergeDirectoryContents(ctx, util.DefaultErrorLogger, rootDigest, nil); err != nil {
		return fmt.Errorf("materialize: %w", err)
	}

	// Guarantee /bin and /var exist — the chroot helper requires them as
	// mount points on the runner container. Images that don't ship one or
	// both get an empty directory here.
	for _, sub := range []string{"bin", "var"} {
		p := filepath.Join(dirPath, sub)
		if err := os.MkdirAll(p, 0o755); err != nil {
			return fmt.Errorf("ensure %s exists: %w", p, err)
		}
	}
	if err := ensureEtcFiles(dirPath); err != nil {
		return fmt.Errorf("prepare /etc: %w", err)
	}
	return nil
}

// etcFiles are the files that ensureEtcFiles creates when the image has no
// such file, with their contents. They are bind mount destinations for the
// chroot helper's default etc-files list, and the helper binds a file only if
// it exists. The loopback entries of /etc/hosts give localhost resolution when
// the helper does not bind its own file.
var etcFiles = []struct {
	name     string
	contents string
}{
	{"hostname", ""},
	{"hosts", "127.0.0.1 localhost\n::1 localhost ip6-localhost ip6-loopback\n"},
	{"resolv.conf", ""},
}

// ensureEtcFiles creates the etcFiles that the image does not have. The
// helper decides whether to bind its own files onto them.
func ensureEtcFiles(dirPath string) error {
	root, err := os.OpenRoot(dirPath)
	if err != nil {
		return err
	}
	defer root.Close()

	if err := root.Mkdir("etc", 0o755); errors.Is(err, os.ErrExist) {
		info, err := root.Lstat("etc")
		if err != nil {
			return err
		}
		// Only add a mount point under an ordinary image directory.
		if !info.IsDir() {
			return nil
		}
	} else if err != nil {
		return err
	}
	for _, f := range etcFiles {
		if err := createFileIfMissing(root, "etc/"+f.name, f.contents); err != nil {
			return fmt.Errorf("/etc/%s: %w", f.name, err)
		}
	}
	return nil
}

func createFileIfMissing(root *os.Root, name, contents string) error {
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		// Preserve existing entries, including symlinks interpreted inside the chroot.
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := file.WriteString(contents); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

func main() {
	program.RunMain(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		if err := logging.Configure(); err != nil {
			return util.StatusWrapWithCode(err, codes.InvalidArgument, "Failed to configure logging")
		}
		if len(os.Args) != 2 {
			return status.Error(codes.InvalidArgument, "Usage: docker_root_fetcher config.jsonnet")
		}
		var config docker_root_fetcher.ApplicationConfiguration
		if err := util.UnmarshalConfigurationFromFile(os.Args[1], &config); err != nil {
			return util.StatusWrapf(err, "Failed to read configuration from %s", os.Args[1])
		}

		lifecycleState, _, err := global.ApplyConfiguration(config.Global, dependenciesGroup)
		if err != nil {
			return util.StatusWrap(err, "Failed to apply global configuration options")
		}

		metrics, metricsShutdown, err := fetcher.InitOTLPMetrics(ctx, "docker_root_fetcher", config.OtlpCollectorEndpoints)
		if err != nil {
			return util.StatusWrap(err, "Failed to initialize metrics")
		}
		if metricsShutdown != nil {
			defer metricsShutdown(ctx)
		}

		// Refuse to start if RootsDirectoryPath is something silly.
		cleanedRoots := filepath.Clean(config.RootsDirectoryPath)
		if cleanedRoots == "/" || cleanedRoots == "." {
			return status.Errorf(codes.InvalidArgument, "RootsDirectoryPath %q must contain at least one path segment", config.RootsDirectoryPath)
		}

		// Wipe leftover state from previous runs. After a fetcher restart
		// there are no live runners holding any of these directories, so
		// anything we find is either an orphaned root from before the
		// restart or a crashed-mid-materialize tempdir.
		if err := os.RemoveAll(config.RootsDirectoryPath); err != nil {
			return util.StatusWrapf(err, "Failed to clear roots directory %v", config.RootsDirectoryPath)
		}
		if err := os.MkdirAll(config.RootsDirectoryPath, 0o755); err != nil {
			return util.StatusWrapf(err, "Failed to create roots directory %v", config.RootsDirectoryPath)
		}

		authConfig, err := fetcher.ParseRegistryAuth(config.RegistryAuthentication)
		if err != nil {
			return util.StatusWrap(err, "Failed to parse registry authentication")
		}
		var pullTimeout time.Duration
		if config.ImagePullTimeout != nil {
			pullTimeout = config.ImagePullTimeout.AsDuration()
		}
		puller := docker.NewImagePuller(authConfig, config.MaximumImageSizeBytes, pullTimeout)

		fetchParallelism := config.FetchParallelism
		if fetchParallelism == 0 {
			return status.Errorf(codes.InvalidArgument, "fetchParallelism not set")
		}
		openDirLimit := config.FetchOpenDirectoryLimit
		if openDirLimit == 0 {
			return status.Errorf(codes.InvalidArgument, "openDirLimit not set")
		}
		maxRoots := int(config.MaximumMaterializedRoots)
		if maxRoots == 0 {
			return status.Errorf(codes.InvalidArgument, "maxRoots not set")
		}
		maxConcurrentFetches := int(config.MaximumConcurrentFetches)
		if maxConcurrentFetches == 0 {
			return status.Errorf(codes.InvalidArgument, "maxConcurrentFetches not set")
		}

		instanceName, _ := bb_digest.NewInstanceName("")
		digestFunction, _ := instanceName.GetDigestFunction(remoteexecution.DigestFunction_SHA256, 0)

		var acquireTimeout time.Duration
		if config.AcquireTimeout != nil {
			acquireTimeout = config.AcquireTimeout.AsDuration()
		}
		var rootUseBoost, maximumRootUseBoost time.Duration
		if config.RootUseBoost != nil {
			rootUseBoost = config.RootUseBoost.AsDuration()
		}
		if config.MaximumRootUseBoost != nil {
			maximumRootUseBoost = config.MaximumRootUseBoost.AsDuration()
		}

		buildUser, err := actionrouter.BuildUserFromProto(config.BuildUser)
		if err != nil {
			return util.StatusWrap(err, "Invalid build user")
		}

		m := &materializer{
			rootsDir:         config.RootsDirectoryPath,
			openDirLimit:     openDirLimit,
			fetchParallelism: fetchParallelism,
			maxMessageSize:   int(config.MaximumMessageSizeBytes),
			digestFunction:   digestFunction,
			puller:           puller,
			buildUser:        buildUser,
			metrics:          metrics,
		}

		server, err := fetcher.NewServer(m, metrics, fetcher.ServerOptions{
			MaxRoots:             maxRoots,
			MaxConcurrentFetches: maxConcurrentFetches,
			AcquireTimeout:       acquireTimeout,
			PrefetchImages:       config.PrefetchImages,
			UseBoost:             rootUseBoost,
			MaxUseBoost:          maximumRootUseBoost,
		})
		if err != nil {
			return util.StatusWrap(err, "Failed to create docker root fetcher")
		}
		handler := &connectionHandler{server: server, metrics: metrics}

		go server.PrefetchImages(ctx, pullTimeout)

		socketPath := config.SocketPath
		listener, err := listenUnixSocket(socketPath)
		if err != nil {
			return err
		}
		defer listener.Close()

		go lifecycleState.MarkReadyAndWait(siblingsGroup)
		slog.Info("docker_root_fetcher: listening", "socket", socketPath)

		var inFlight atomic.Int64
		go func() {
			<-ctx.Done()
			slog.Info("docker_root_fetcher: shutdown initiated...")
			for inFlight.Load() > 0 {
				time.Sleep(time.Second)
			}
			slog.Info("docker_root_fetcher: closing listener")
			listener.Close()
		}()

		for {
			conn, err := listener.Accept()
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			inFlight.Add(1)
			go func() {
				defer inFlight.Add(-1)
				// Pass background so that clients can finish when we're
				// being terminated.
				handler.handleConnection(context.Background(), conn)
			}()
		}
	})
}
