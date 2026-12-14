package storage_test

import (
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/storage"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/workfence"
	"google.golang.org/api/option"
)

type mockMultipartFile struct {
	*strings.Reader
}

func (f *mockMultipartFile) Close() error {
	return nil
}

var _ = Describe("GCS client", func() {
	Describe("UploadFile", func() {
		It("uploads an object through the mocked transport", func() {
			transport := testhelpers.NewMockTransport()
			transport.New("https://storage.googleapis.com").
				Post("/upload/storage/v1/b/test-bucket/o?alt=json&name=videos/demo.mp4&prettyPrint=false&projection=full&uploadType=multipart").
				Reply(http.StatusOK).
				JSON(map[string]any{"name": "videos/demo.mp4"})

			client, err := storage.NewClient(
				context.Background(),
				"test-bucket",
				option.WithHTTPClient(&http.Client{Transport: transport}),
				option.WithoutAuthentication(),
			)
			Expect(err).NotTo(HaveOccurred())

			file := multipart.File(&mockMultipartFile{Reader: strings.NewReader("mock data")})
			gcsURI, err := client.UploadFile(context.Background(), file, "videos/demo.mp4")
			Expect(err).NotTo(HaveOccurred())
			Expect(gcsURI).To(Equal("gs://test-bucket/videos/demo.mp4"))
			Expect(transport.Verify()).To(Succeed())
			Expect(transport.Requests()).To(HaveLen(1))
		})

		It("returns an error when the upload request fails", func() {
			transport := testhelpers.NewMockTransport()
			transport.New("https://storage.googleapis.com").
				Post("/upload/storage/v1/b/test-bucket/o?alt=json&name=videos/demo.mp4&prettyPrint=false&projection=full&uploadType=multipart").
				Reply(http.StatusInternalServerError).
				JSON(map[string]any{
					"error": map[string]any{
						"message": "upload failed",
					},
				})

			client, err := storage.NewClient(
				context.Background(),
				"test-bucket",
				option.WithHTTPClient(&http.Client{Transport: transport}),
				option.WithoutAuthentication(),
			)
			Expect(err).NotTo(HaveOccurred())

			file := multipart.File(&mockMultipartFile{Reader: strings.NewReader("mock data")})
			_, err = client.UploadFile(context.Background(), file, "videos/demo.mp4")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("Writer.Close"))
			Expect(transport.Verify()).To(Succeed())
		})
	})

	Describe("DownloadFile", func() {
		It("downloads an object through the mocked transport", func() {
			transport := testhelpers.NewMockTransport()
			transport.New("https://storage.googleapis.com").
				Get("/test-bucket/file.txt").
				Reply(http.StatusOK).
				BodyString("downloaded data")

			client, err := storage.NewClient(
				context.Background(),
				"test-bucket",
				option.WithHTTPClient(&http.Client{Transport: transport}),
				option.WithoutAuthentication(),
			)
			Expect(err).NotTo(HaveOccurred())

			tmpDir := GinkgoT().TempDir()
			destPath := filepath.Join(tmpDir, "file.txt")

			Expect(client.DownloadFile(context.Background(), "gs://test-bucket/file.txt", destPath)).To(Succeed())
			data, err := os.ReadFile(destPath)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(data)).To(Equal("downloaded data"))
			Expect(transport.Verify()).To(Succeed())
			Expect(transport.Requests()).To(HaveLen(1))
		})

		It("returns an error for invalid GCS URIs before making a request", func() {
			client, err := storage.NewClient(
				context.Background(),
				"test-bucket",
				option.WithHTTPClient(&http.Client{Transport: testhelpers.NewMockTransport()}),
				option.WithoutAuthentication(),
			)
			Expect(err).NotTo(HaveOccurred())

			err = client.DownloadFile(context.Background(), "https://example.test/file.txt", filepath.Join(GinkgoT().TempDir(), "file.txt"))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid GCS URI"))
		})
	})

	Describe("ParseGCSURI", func() {
		It("parses valid URIs", func() {
			bucket, object, err := storage.ParseGCSURI("gs://test-bucket/path/to/file.txt")
			Expect(err).NotTo(HaveOccurred())
			Expect(bucket).To(Equal("test-bucket"))
			Expect(object).To(Equal("path/to/file.txt"))
		})

		It("rejects URIs without the gs scheme", func() {
			_, _, err := storage.ParseGCSURI("https://example.test/file.txt")
			Expect(err).To(HaveOccurred())
		})

		It("rejects malformed URIs", func() {
			_, _, err := storage.ParseGCSURI("gs://test-bucket")
			Expect(err).To(HaveOccurred())
		})
	})

	Describe("workfence RoundTripper", func() {
		It("blocks DownloadFile and UploadFromFile before HTTP dispatch when guarded", func() {
			transport := testhelpers.NewMockTransport()
			client, err := testhelpers.NewStorageClient("test-bucket", transport)
			Expect(err).NotTo(HaveOccurred())

			errFenced := errors.New("session work cancelled")
			ctx := workfence.WithGuard(context.Background(), func(context.Context) error {
				return errFenced
			})

			tmpDir := GinkgoT().TempDir()
			destPath := filepath.Join(tmpDir, "blocked.mp4")
			err = client.DownloadFile(ctx, "gs://test-bucket/videos/blocked.mp4", destPath)
			Expect(errors.Is(err, errFenced)).To(BeTrue())

			srcPath := filepath.Join(tmpDir, "upload.mp4")
			Expect(os.WriteFile(srcPath, []byte("video"), 0o600)).To(Succeed())
			_, err = client.UploadFromFile(ctx, srcPath, "videos/upload.mp4")
			Expect(errors.Is(err, errFenced)).To(BeTrue())

			Expect(transport.Requests()).To(BeEmpty())
		})

		It("allows DeleteObject cleanup even when the workfence guard rejects", func() {
			transport := testhelpers.NewMockTransport()
			transport.New(testhelpers.GCSBaseURL).
				Delete("/storage/v1/b/test-bucket/o/videos/temp.mp4").
				Reply(http.StatusNoContent)

			client, err := testhelpers.NewStorageClient("test-bucket", transport)
			Expect(err).NotTo(HaveOccurred())

			errFenced := errors.New("session work cancelled")
			ctx := workfence.WithGuard(context.Background(), func(context.Context) error {
				return errFenced
			})

			Expect(client.DeleteObject(ctx, "videos/temp.mp4")).To(Succeed())
			Expect(transport.Verify()).To(Succeed())
		})

		It("aborts NewReaderWithGeneration reads when the guarded context is cancelled mid-stream", func() {
			transport := testhelpers.NewMockTransport()
			transport.New(testhelpers.GCSBaseURL).
				Get("/test-bucket/videos/stream.mp4?generation=5").
				Reply(http.StatusOK).
				BodyString("chunk-stream-bytes")

			client, err := testhelpers.NewStorageClient("test-bucket", transport)
			Expect(err).NotTo(HaveOccurred())

			ctx, cancel := context.WithCancel(workfence.WithGuard(context.Background(), func(context.Context) error {
				return nil
			}))
			defer cancel()

			reader, err := client.NewReaderWithGeneration(ctx, "videos/stream.mp4", 5)
			Expect(err).NotTo(HaveOccurred())
			defer reader.Close()

			buf := make([]byte, 5)
			n, err := io.ReadFull(reader, buf)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(buf[:n])).To(Equal("chunk"))

			cancel()
			n, err = reader.Read(buf)
			Expect(n).To(Equal(0))
			Expect(errors.Is(err, context.Canceled)).To(BeTrue())
			Expect(transport.Verify()).To(Succeed())
		})
	})
})
