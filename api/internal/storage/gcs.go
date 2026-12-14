package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"os"
	"sort"
	"strings"
	"time"

	gcs "cloud.google.com/go/storage"
	"github.com/wod-strategist/api/internal/workfence"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	htransport "google.golang.org/api/transport/http"
)

type Client struct {
	bucketName string
	client     *gcs.Client
	signEmail  string
	signKey    []byte
}

type ObjectInfo struct {
	Name    string
	Created time.Time
}

type SizedObjectInfo struct {
	Name       string
	Size       int64
	Generation int64
	Created    time.Time
}

func NewClient(ctx context.Context, bucketName string, opts ...option.ClientOption) (*Client, error) {
	hcOpts := make([]option.ClientOption, 0, len(opts)+2)
	if os.Getenv("STORAGE_EMULATOR_HOST") != "" {
		hcOpts = append(hcOpts, option.WithoutAuthentication())
	} else {
		hcOpts = append(hcOpts, option.WithScopes(gcs.ScopeFullControl, "https://www.googleapis.com/auth/cloud-platform"))
	}
	hcOpts = append(hcOpts, opts...)
	hc, _, err := htransport.NewClient(ctx, hcOpts...)
	if err != nil {
		return nil, err
	}
	wrapped := *hc
	wrapped.Transport = workfence.WrapTransport(hc.Transport)

	clientOpts := make([]option.ClientOption, 0, len(opts)+1)
	clientOpts = append(clientOpts, opts...)
	clientOpts = append(clientOpts, option.WithHTTPClient(&wrapped))
	client, err := gcs.NewClient(ctx, clientOpts...)
	if err != nil {
		return nil, err
	}
	return &Client{
		bucketName: bucketName,
		client:     client,
	}, nil
}

// SetSigningCredentials injects signing credentials for GenerateSignedURL.
// In production these remain empty and the GCS library uses ADC.
// In tests, inject a test RSA key so signing works without real GCP auth.
func (c *Client) SetSigningCredentials(email string, key []byte) {
	c.signEmail = email
	c.signKey = key
}

func (c *Client) GenerateSignedURL(objectName string, method string, expires time.Duration) (string, error) {
	opts := &gcs.SignedURLOptions{
		Scheme:  gcs.SigningSchemeV4,
		Method:  method,
		Expires: time.Now().Add(expires),
	}
	if c.signEmail != "" && len(c.signKey) > 0 {
		opts.GoogleAccessID = c.signEmail
		opts.PrivateKey = c.signKey
	}
	u, err := c.client.Bucket(c.bucketName).SignedURL(objectName, opts)
	if err != nil {
		return "", fmt.Errorf("Bucket(%q).SignedURL: %w", c.bucketName, err)
	}
	return u, nil
}

// GenerateCreateSignedURL creates a V4 PUT signed URL for uploading sensor telemetry.
func (c *Client) GenerateCreateSignedURL(objectName string, contentType string, sha256Hex string, expires time.Duration) (string, map[string]string, error) {
	requiredHeaders := map[string]string{
		"Content-Type": contentType,
	}

	opts := &gcs.SignedURLOptions{
		Scheme:  gcs.SigningSchemeV4,
		Method:  "PUT",
		Expires: time.Now().Add(expires),
	}
	if c.signEmail != "" && len(c.signKey) > 0 {
		opts.GoogleAccessID = c.signEmail
		opts.PrivateKey = c.signKey
	}
	u, err := c.client.Bucket(c.bucketName).SignedURL(objectName, opts)
	if err != nil {
		return "", nil, fmt.Errorf("Bucket(%q).SignedURL: %w", c.bucketName, err)
	}
	return u, requiredHeaders, nil
}

// ObjectAttrs fetches metadata attributes for an object in the bucket.
func (c *Client) ObjectAttrs(ctx context.Context, objectName string) (*gcs.ObjectAttrs, error) {
	return c.client.Bucket(c.bucketName).Object(objectName).Attrs(ctx)
}

// NewReaderWithGeneration opens an object reader pinned to a specific GCS object generation.
func (c *Client) NewReaderWithGeneration(ctx context.Context, objectName string, generation int64) (io.ReadCloser, error) {
	return c.client.Bucket(c.bucketName).Object(objectName).Generation(generation).NewReader(ctx)
}

// CopyObjectGeneration publishes immutable bytes without overwriting a newer
// destination. A zero expected generation means the destination must not exist.
func (c *Client) CopyObjectGeneration(ctx context.Context, source string, sourceGeneration int64, destination string, expectedGeneration int64, metadata map[string]string) (*gcs.ObjectAttrs, error) {
	condition := gcs.Conditions{GenerationMatch: expectedGeneration}
	if expectedGeneration == 0 {
		condition = gcs.Conditions{DoesNotExist: true}
	}
	copy := c.client.Bucket(c.bucketName).Object(destination).If(condition).CopierFrom(c.client.Bucket(c.bucketName).Object(source).Generation(sourceGeneration))
	copy.Metadata = metadata
	return copy.Run(ctx)
}

func (c *Client) UploadFile(ctx context.Context, file multipart.File, filename string) (string, error) {
	wc := c.client.Bucket(c.bucketName).Object(filename).NewWriter(ctx)
	if _, err := io.Copy(wc, file); err != nil {
		return "", fmt.Errorf("io.Copy: %w", err)
	}
	if err := wc.Close(); err != nil {
		return "", fmt.Errorf("Writer.Close: %w", err)
	}

	// Construct the GCS URI (gs://...) which allows internal access without public internet
	// Or use https://storage.googleapis.com/... if you need HTTP access
	// For worker processing, gs:// is usually fine if using Google SDKs, but let's return standard GCS URI
	return fmt.Sprintf("gs://%s/%s", c.bucketName, filename), nil
}

func (c *Client) DownloadFile(ctx context.Context, gcsURI, destPath string) error {
	return c.DownloadFileWithGeneration(ctx, gcsURI, 0, destPath)
}

func (c *Client) DownloadFileWithGeneration(ctx context.Context, gcsURI string, generation int64, destPath string) error {
	bucket, object, err := ParseGCSURI(gcsURI)
	if err != nil {
		return err
	}
	if bucket != c.bucketName {
		return fmt.Errorf("bucket %q does not match configured bucket %q", bucket, c.bucketName)
	}

	obj := c.client.Bucket(c.bucketName).Object(object)
	if generation > 0 {
		obj = obj.Generation(generation)
	}
	rc, err := obj.NewReader(ctx)
	if err != nil {
		return fmt.Errorf("Object(%q).NewReader: %w", object, err)
	}
	defer rc.Close()

	f, err := os.Create(destPath)
	if err != nil {
		return fmt.Errorf("os.Create: %w", err)
	}
	_, copyErr := io.Copy(f, rc)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(destPath)
		return fmt.Errorf("io.Copy: %w", copyErr)
	}
	return closeErr
}

func (c *Client) BucketName() string {
	if c == nil {
		return ""
	}
	return c.bucketName
}

func (c *Client) ListSizedObjectInfos(ctx context.Context, prefix string) ([]SizedObjectInfo, error) {
	it := c.client.Bucket(c.bucketName).Objects(ctx, &gcs.Query{Prefix: prefix})
	var objects []SizedObjectInfo
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("Bucket(%q).Objects(%q): %w", c.bucketName, prefix, err)
		}
		objects = append(objects, SizedObjectInfo{
			Name:       attrs.Name,
			Size:       attrs.Size,
			Generation: attrs.Generation,
			Created:    attrs.Created,
		})
	}
	sort.Slice(objects, func(i, j int) bool {
		return objects[i].Created.Before(objects[j].Created)
	})
	return objects, nil
}

func (c *Client) ListObjectInfos(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	it := c.client.Bucket(c.bucketName).Objects(ctx, &gcs.Query{Prefix: prefix})
	var objects []ObjectInfo
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("Bucket(%q).Objects(%q): %w", c.bucketName, prefix, err)
		}
		objects = append(objects, ObjectInfo{
			Name:    attrs.Name,
			Created: attrs.Created,
		})
	}

	sort.Slice(objects, func(i, j int) bool {
		return objects[i].Created.Before(objects[j].Created)
	})

	return objects, nil
}

// ListObjects returns the object names under the given prefix in the client's bucket,
// sorted by creation time (oldest first) to guarantee chronological order.
func (c *Client) ListObjects(ctx context.Context, prefix string) ([]string, error) {
	infos, err := c.ListObjectInfos(ctx, prefix)
	if err != nil {
		return nil, err
	}

	objects := make([]string, len(infos))
	for i, info := range infos {
		objects[i] = info.Name
	}
	return objects, nil
}

// UploadFromFile uploads a local file to GCS and returns the gs:// URI.
func (c *Client) UploadFromFile(ctx context.Context, localPath, objectName string) (string, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return "", fmt.Errorf("os.Open: %w", err)
	}
	defer f.Close()

	wc := c.client.Bucket(c.bucketName).Object(objectName).NewWriter(ctx)
	if _, err := io.Copy(wc, f); err != nil {
		return "", fmt.Errorf("io.Copy: %w", err)
	}
	if err := wc.Close(); err != nil {
		return "", fmt.Errorf("Writer.Close: %w", err)
	}
	return fmt.Sprintf("gs://%s/%s", c.bucketName, objectName), nil
}

func ParseGCSURI(uri string) (bucket, object string, err error) {
	if !strings.HasPrefix(uri, "gs://") {
		return "", "", fmt.Errorf("invalid GCS URI: %s", uri)
	}
	parts := strings.SplitN(strings.TrimPrefix(uri, "gs://"), "/", 2)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid GCS URI format: %s", uri)
	}
	return parts[0], parts[1], nil
}

// DeleteObject is idempotent so a partially completed session cleanup can resume.
func (c *Client) DeleteObject(ctx context.Context, objectName string) error {
	err := c.client.Bucket(c.bucketName).Object(objectName).Delete(workfence.AllowCleanup(ctx))
	if errors.Is(err, gcs.ErrObjectNotExist) {
		return nil
	}
	return err
}
