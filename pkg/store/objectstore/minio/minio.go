package minio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"strings"
	"time"

	logging "github.com/ipfs/go-log/v2"
	"github.com/minio/minio-go/v7"

	"github.com/fil-forge/piri/lib/telemetry"
	"github.com/fil-forge/piri/pkg/store/objectstore"
)

var log = logging.Logger("objectstore/minio")

type Store struct {
	client *minio.Client
	bucket string
	// keyPrefix is prepended to every key the caller passes, so the store
	// occupies one folder of a bucket it may share with others.
	keyPrefix string
	// uploadPartConcurrency parts of uploadPartSize bytes are sent at once by
	// one Put, which holds that many bytes of buffers.
	uploadPartConcurrency uint
	uploadPartSize        uint64
}

const (
	defaultUploadPartConcurrency uint   = 4
	defaultUploadPartSize        uint64 = 16 << 20 // 16 MiB
)

// maxIdleConns is how many idle connections the store keeps to its endpoint.
// minio-go's default keeps 16. One Put uploads four parts at a time by default and
// one read is a HEAD and a GET, so a busy node runs well over 100 requests
// at once: with 16 kept, most requests opened a connection, and prod spent
// about 9% of Piri's CPU on TLS handshakes with its object store.
const maxIdleConns = 512

// Option configures a Store.
type Option func(*Store)

// WithKeyPrefix stores every object under prefix in the bucket. Keys the
// store returns, such as those ListPrefix yields, have the prefix removed.
func WithKeyPrefix(prefix string) Option {
	return func(s *Store) {
		s.keyPrefix = prefix
	}
}

// WithUploadParts sets how many parts of one Put are sent at once, and the
// size of a part in bytes. Zero keeps the default of either.
func WithUploadParts(concurrency uint, size uint64) Option {
	return func(s *Store) {
		if concurrency != 0 {
			s.uploadPartConcurrency = concurrency
		}
		if size != 0 {
			s.uploadPartSize = size
		}
	}
}

func New(endpoint, bucket string, opts minio.Options, storeOpts ...Option) (*Store, error) {
	// Every object store call is a client span on the caller's trace.
	base := opts.Transport
	if base == nil {
		tr, err := minio.DefaultTransport(opts.Secure)
		if err != nil {
			return nil, fmt.Errorf("creating transport: %w", err)
		}
		tr.MaxIdleConns = maxIdleConns
		tr.MaxIdleConnsPerHost = maxIdleConns
		base = tr
	}
	opts.Transport = telemetry.NewTransport(base)
	client, err := minio.New(endpoint, &opts)
	if err != nil {
		return nil, err
	}

	// allow for 5 seconds to check for existing bucket, and or create one.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()
	if exists, err := client.BucketExists(ctx, bucket); err != nil {
		return nil, fmt.Errorf("failed to check if bucket %s exists: %s", bucket, err)
	} else if !exists {
		if err := client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{}); err != nil {
			return nil, fmt.Errorf("failed to create bucket %s: %s", bucket, err)
		}
	}

	store := &Store{
		client:                client,
		bucket:                bucket,
		uploadPartConcurrency: defaultUploadPartConcurrency,
		uploadPartSize:        defaultUploadPartSize,
	}
	for _, opt := range storeOpts {
		opt(store)
	}
	log.Infow("object store upload parts", "bucket", bucket, "key_prefix", store.keyPrefix,
		"upload_part_concurrency", store.uploadPartConcurrency, "upload_part_size", store.uploadPartSize)
	return store, nil
}

func (s *Store) IsOnline() bool {
	return s.client.IsOnline()
}

func (s *Store) Delete(ctx context.Context, key string) error {
	return s.client.RemoveObject(ctx, s.bucket, s.keyPrefix+key, minio.RemoveObjectOptions{})
}

func (s *Store) Put(ctx context.Context, key string, size uint64, body io.Reader) error {
	key = s.keyPrefix + key
	start := time.Now()
	log.Debugw("putting object", "bucket", s.bucket, "key", key, "size", size)
	if s.uploadPartConcurrency == 1 && size > s.uploadPartSize {
		body = &readToEnd{body: body, left: int64(size)}
	}
	obj, err := s.client.PutObject(
		ctx,
		s.bucket,
		key,
		body,
		int64(size),
		minio.PutObjectOptions{
			ConcurrentStreamParts: true,
			NumThreads:            s.uploadPartConcurrency,
			PartSize:              s.uploadPartSize, // parallel path otherwise assumes a 5 TiB object
		},
	)
	if err != nil {
		log.Errorw("failed to put object", "bucket", s.bucket, "key", key, "size", size, "error", err)
		return fmt.Errorf("put object with key %s: %w", key, err)
	}
	// NB: it's highly unlikely this condition evaluates to true since minio will fail the Put operation
	// if the passed size doesn't match the `body` size. If for some reason that constrain isn't enforced for whatever
	// reason we can fall back to this.
	if obj.Size != int64(size) {
		log.Errorw("put object size mismatch", "bucket", s.bucket, "key", key, "expected_size", obj.Size, "actual_size", size)
		// Clean up the partial object
		deleteErr := s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{})
		if deleteErr != nil {
			// Log but don't mask the original error
			log.Errorw("failed to clean up partial object", "bucket", s.bucket, "key", key, "error", deleteErr)
		}

		return fmt.Errorf("put object size mismatch: got %d, expected %d", obj.Size, size)
	}
	log.Debugw("put object", "bucket", s.bucket, "key", key, "size", size, "duration", time.Since(start))
	return nil
}

// readToEnd reads body to its end before it hands over the last of its bytes.
// Sending one part at a time, minio-go stops reading once it has the size it was
// given, and drops an error that comes with the last bytes. A body reports a
// digest or length that does not match only at its end, so without this the
// upload would complete with the wrong bytes.
type readToEnd struct {
	body io.Reader
	left int64
}

func (r *readToEnd) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	if err != nil && err != io.EOF {
		return 0, err
	}
	r.left -= int64(n)
	if r.left == 0 && err == nil {
		var extra [1]byte
		n, err := io.ReadFull(r.body, extra[:])
		if err != nil && err != io.EOF {
			return 0, err
		}
		r.left -= int64(n)
	}
	if r.left < 0 {
		return 0, errors.New("body is longer than the object size")
	}
	return n, err
}

var _ objectstore.Mover = (*Store)(nil)

// Move copies src to dst inside the bucket, then removes src: the bytes do not
// leave MinIO. A move interrupted between the two leaves both, and moving
// again copies once more and removes src.
func (s *Store) Move(ctx context.Context, src, dst string) error {
	_, err := s.client.CopyObject(ctx,
		minio.CopyDestOptions{Bucket: s.bucket, Object: s.keyPrefix + dst},
		minio.CopySrcOptions{Bucket: s.bucket, Object: s.keyPrefix + src},
	)
	if err != nil {
		var merr minio.ErrorResponse
		if !errors.As(err, &merr) || merr.Code != minio.NoSuchKey {
			return fmt.Errorf("copying %s to %s: %w", src, dst, err)
		}
		exists, err := s.Exists(ctx, dst)
		if err != nil {
			return err
		}
		if !exists {
			return objectstore.ErrNotExist
		}
		return nil
	}
	if err := s.client.RemoveObject(ctx, s.bucket, s.keyPrefix+src, minio.RemoveObjectOptions{}); err != nil {
		return fmt.Errorf("removing %s after copying it to %s: %w", src, dst, err)
	}
	return nil
}

type MinioObject struct {
	object *minio.Object
	size   int64
}

func (o *MinioObject) Size() int64 {
	return o.size
}

func (o *MinioObject) Body() io.ReadCloser {
	return o.object
}

func (s *Store) Get(ctx context.Context, key string, opts ...objectstore.GetOption) (objectstore.Object, error) {
	key = s.keyPrefix + key
	start := time.Now()
	config := objectstore.NewGetConfig()
	config.ProcessOptions(opts)
	log.Debugw("getting object", "bucket", s.bucket, "key", key, "options", config)

	isRangeReq := config.Range().Start > 0 || config.Range().End != nil

	// For range requests, we cannot rely on Stat() due to a known issue in minio-go
	// where calling Stat() interferes with range requests and causes the entire file to be returned
	statObj, err := s.client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		var merr minio.ErrorResponse
		if errors.As(err, &merr) {
			if merr.Code == minio.NoSuchKey {
				return nil, objectstore.ErrNotExist
			}
		}
		log.Errorw("get object stat failed", "bucket", s.bucket, "key", key, "error", err)
		return nil, fmt.Errorf("get object with key %s: %w", key, err)
	}
	size := statObj.Size

	miOpts := minio.GetObjectOptions{}
	// Check if a range is specified
	if isRangeReq {
		if !rangeSatisfiable(config.Range().Start, config.Range().End, uint64(size)) {
			return nil, objectstore.ErrRangeNotSatisfiable{Range: config.Range()}
		}

		rStart := int64(config.Range().Start)
		var rEnd int64

		if config.Range().End != nil {
			// Use the specified end position (inclusive)
			rEnd = int64(*config.Range().End)
		} else {
			// If no end specified, read to end of file
			// In minio-go, use 0 as end to read from start to EOF
			rEnd = 0
		}

		if err := miOpts.SetRange(rStart, rEnd); err != nil {
			log.Errorw("getting object failed to set range", "bucket", s.bucket, "key", key, "error", err)
			return nil, fmt.Errorf("invalid range options for key %s with start %d end %d: %w", key, rStart, rEnd, err)
		}
		log.Debugw("range set successfully", "start", rStart, "end", rEnd)
	}
	obj, err := s.client.GetObject(ctx, s.bucket, key, miOpts)
	if err != nil {
		var merr minio.ErrorResponse
		if errors.As(err, &merr) {
			if merr.Code == minio.NoSuchKey {
				return nil, objectstore.ErrNotExist
			}
		}
		log.Errorw("get object failed", "bucket", s.bucket, "key", key, "error", err)
		return nil, fmt.Errorf("get object with key %s: %w", key, err)
	}

	log.Debugw("got object", "bucket", s.bucket, "key", key, "size", size, "duration", time.Since(start), "options", config)

	return &MinioObject{
		object: obj,
		size:   size,
	}, nil
}

// Exists checks if an object with the given key exists in the store.
// Returns true if the object exists, false if it doesn't exist, or an error
// if the check fails for other reasons.
func (s *Store) Exists(ctx context.Context, key string) (bool, error) {
	_, err := s.client.StatObject(ctx, s.bucket, s.keyPrefix+key, minio.StatObjectOptions{})
	if err != nil {
		var merr minio.ErrorResponse
		if errors.As(err, &merr) {
			if merr.Code == "NoSuchKey" {
				return false, nil
			}
		}
		return false, fmt.Errorf("checking existence of key %s: %w", key, err)
	}
	return true, nil
}

// ListPrefix returns an iterator that yields all object keys with the given prefix.
// The iterator yields (key, error) pairs. If an error is encountered during listing,
// it will be yielded and iteration will stop.
func (s *Store) ListPrefix(ctx context.Context, prefix string) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		objectCh := s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{
			Prefix:    s.keyPrefix + prefix,
			Recursive: true,
		})

		for object := range objectCh {
			if object.Err != nil {
				yield("", fmt.Errorf("listing objects with prefix %s: %w", prefix, object.Err))
				return
			}
			if !yield(strings.TrimPrefix(object.Key, s.keyPrefix), nil) {
				return
			}
		}
	}
}

// rangeSatisfiable determines if the provided start/end byte range is
// valid given the total size of the blob.
func rangeSatisfiable(start uint64, end *uint64, size uint64) bool {
	if size > 0 && start >= size {
		return false
	}
	if end != nil {
		if start > *end {
			return false
		}
		if *end >= size {
			return false
		}
	}
	return true
}
