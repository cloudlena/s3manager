//go:build emulator

package s3manager_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/cloudlena/s3manager/internal/app/s3manager"
	"github.com/gorilla/mux"
	"github.com/matryer/is"
	"github.com/minio/minio-go/v7"
)

// emulatorEndpointEnv names the environment variable that holds the address of a
// running AWS Emulator, such as https://127.0.0.1:9297. `make test-emulator`
// starts one and sets it.
const emulatorEndpointEnv = "S3MANAGER_EMULATOR_ENDPOINT"

// emulatorApp is the app's router, wired the way main.go wires it, on top of
// a real S3 API served by AWS Emulator.
type emulatorApp struct {
	server *httptest.Server
	// s3 is a client for the emulator's endpoint, for fetching presigned links.
	s3 *http.Client
	// client is the instance's own S3 client, for setup and cleanup that
	// should not depend on the handlers under test.
	client s3manager.S3
}

// newEmulatorApp starts the app against the emulator, skipping the test if no
// emulator is configured. The emulator runs without request authentication, so
// the credentials are placeholders. Its certificate is self-signed, which the
// instance is told to accept as it would be for any local S3.
func newEmulatorApp(t *testing.T) *emulatorApp {
	t.Helper()

	endpoint := os.Getenv(emulatorEndpointEnv)
	if endpoint == "" {
		t.Skipf("%s is not set; run `make test-emulator`", emulatorEndpointEnv)
	}
	endpointURL, err := url.Parse(endpoint)
	if err != nil {
		t.Fatalf("invalid %s: %v", emulatorEndpointEnv, err)
	}

	instances, err := s3manager.NewS3Instances([]s3manager.S3InstanceConfig{{
		Name:                "emulator",
		Endpoint:            endpointURL.Host,
		AccessKeyID:         "test",
		SecretAccessKey:     "test",
		Region:              "us-east-1",
		UseSSL:              endpointURL.Scheme == "https",
		SkipSSLVerification: true,
		SignatureType:       "V4",
		BucketLookup:        "Path",
	}})
	if err != nil {
		t.Fatalf("error creating S3 instances: %v", err)
	}

	opts := s3manager.Options{AllowDelete: true, ShowMetadata: true}
	templates := os.DirFS("../../../web/template")
	withInstance := func(handler func(s3manager.S3) http.HandlerFunc) http.Handler {
		return s3manager.WithInstance(instances, handler)
	}
	withInstanceAndOptions := func(handler func(s3manager.S3, s3manager.Options) http.HandlerFunc) http.Handler {
		return withInstance(func(s3 s3manager.S3) http.HandlerFunc { return handler(s3, opts) })
	}

	r := mux.NewRouter()
	r.Handle("/{instance}/buckets", s3manager.HandleBucketsView(instances, templates, opts)).Methods(http.MethodGet)
	r.Handle("/{instance}/buckets/{bucketName}{path:(?:/.*)?}", s3manager.HandleBucketView(instances, templates, opts)).Methods(http.MethodGet)
	r.Handle("/{instance}/api/buckets", withInstance(s3manager.HandleCreateBucket)).Methods(http.MethodPost)
	r.Handle("/{instance}/api/buckets/{bucketName}/objects", withInstanceAndOptions(s3manager.HandleCreateObject)).Methods(http.MethodPost)
	r.Handle("/{instance}/api/buckets/{bucketName}/objects/bulk-download", withInstanceAndOptions(s3manager.HandleBulkDownloadObjects)).Methods(http.MethodPost)
	r.Handle("/{instance}/api/buckets/{bucketName}/objects/bulk-delete", withInstance(s3manager.HandleBulkDeleteObjects)).Methods(http.MethodPost)
	r.Handle("/{instance}/api/buckets/{bucketName}/objects/{objectName:.*}/url", s3manager.HandleGenerateURL(instances)).Methods(http.MethodGet)
	r.Handle("/{instance}/api/buckets/{bucketName}/objects/{objectName:.*}/metadata", withInstanceAndOptions(s3manager.HandleGetObjectMetadata)).Methods(http.MethodGet)
	r.Handle("/{instance}/api/buckets/{bucketName}/objects/{objectName:.*}", withInstanceAndOptions(s3manager.HandleGetObject)).Methods(http.MethodGet)
	r.Handle("/{instance}/api/buckets/{bucketName}", withInstance(s3manager.HandleDeleteBucket)).Methods(http.MethodDelete)

	instance, err := instances.Get("emulator")
	if err != nil {
		t.Fatalf("error getting S3 instance: %v", err)
	}

	server := httptest.NewServer(r)
	t.Cleanup(server.Close)

	return &emulatorApp{
		server: server,
		client: instance.Client,
		s3: &http.Client{Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
		}},
	}
}

// do sends a request to the app.
func (a *emulatorApp) do(t *testing.T, method, path, contentType string, body io.Reader) *http.Response {
	t.Helper()

	// Cleanups send requests too, by which time the test's own context is done.
	req, err := http.NewRequestWithContext(context.WithoutCancel(t.Context()), method, a.server.URL+"/emulator"+path, body)
	if err != nil {
		t.Fatalf("error creating request: %v", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := a.server.Client().Do(req)
	if err != nil {
		t.Fatalf("error sending request: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })

	return resp
}

// bodyOf reads a response's whole body.
func bodyOf(t *testing.T, resp *http.Response) []byte {
	t.Helper()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("error reading response body: %v", err)
	}

	return body
}

// createBucket creates a bucket through the app and removes it at the end of the test.
func (a *emulatorApp) createBucket(t *testing.T, name string) {
	t.Helper()
	is := is.New(t)

	resp := a.do(t, http.MethodPost, "/api/buckets", "application/json", strings.NewReader(fmt.Sprintf(`{"name":%q}`, name)))
	is.Equal(resp.StatusCode, http.StatusCreated)

	t.Cleanup(func() {
		// Whatever is left in the bucket has to go before the bucket can. It is
		// emptied through the S3 client rather than the bulk-delete handler, so
		// that emptying doesn't depend on the handler under test.
		ctx := context.WithoutCancel(t.Context())
		objects := a.client.ListObjects(ctx, name, minio.ListObjectsOptions{Recursive: true})
		for removeErr := range a.client.RemoveObjects(ctx, name, objects, minio.RemoveObjectsOptions{}) {
			t.Errorf("error removing object %s: %v", removeErr.ObjectName, removeErr.Err)
		}

		resp := a.do(t, http.MethodDelete, "/api/buckets/"+name, "", nil)
		if resp.StatusCode != http.StatusNoContent {
			t.Errorf("deleting bucket %s: got status %d, want %d: %s", name, resp.StatusCode, http.StatusNoContent, bodyOf(t, resp))
		}
	})
}

// upload stores an object through the app.
func (a *emulatorApp) upload(t *testing.T, bucket, key, content string) {
	t.Helper()
	is := is.New(t)

	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	is.NoErr(form.WriteField("path", key))
	file, err := form.CreateFormFile("file", "upload.txt")
	is.NoErr(err)
	_, err = file.Write([]byte(content))
	is.NoErr(err)
	is.NoErr(form.Close())

	resp := a.do(t, http.MethodPost, "/api/buckets/"+bucket+"/objects", form.FormDataContentType(), &body)
	is.Equal(resp.StatusCode, http.StatusCreated)
}

func TestEmulator(t *testing.T) {
	app := newEmulatorApp(t)
	bucket := "s3manager-it-" + strings.ToLower(rand.Text()[:12])
	app.createBucket(t, bucket)

	t.Run("lists the bucket", func(t *testing.T) {
		is := is.New(t)

		resp := app.do(t, http.MethodGet, "/buckets", "", nil)
		is.Equal(resp.StatusCode, http.StatusOK)
		is.True(strings.Contains(string(bodyOf(t, resp)), bucket))
	})

	t.Run("uploads, shows and downloads an object", func(t *testing.T) {
		is := is.New(t)
		app.upload(t, bucket, "docs/hello.txt", "hello emulator")

		resp := app.do(t, http.MethodGet, "/buckets/"+bucket, "", nil)
		is.Equal(resp.StatusCode, http.StatusOK)
		is.True(strings.Contains(string(bodyOf(t, resp)), "docs"))

		resp = app.do(t, http.MethodGet, "/buckets/"+bucket+"/docs/", "", nil)
		is.Equal(resp.StatusCode, http.StatusOK)
		is.True(strings.Contains(string(bodyOf(t, resp)), "hello.txt"))

		resp = app.do(t, http.MethodGet, "/api/buckets/"+bucket+"/objects/docs/hello.txt", "", nil)
		is.Equal(resp.StatusCode, http.StatusOK)
		is.Equal(string(bodyOf(t, resp)), "hello emulator")
		is.True(strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment"))
	})

	t.Run("returns the metadata of an object", func(t *testing.T) {
		is := is.New(t)

		resp := app.do(t, http.MethodGet, "/api/buckets/"+bucket+"/objects/docs/hello.txt/metadata", "", nil)
		is.Equal(resp.StatusCode, http.StatusOK)
		var metadata struct {
			Key  string `json:"key"`
			Size int64  `json:"size"`
		}
		is.NoErr(json.Unmarshal(bodyOf(t, resp), &metadata))
		is.Equal(metadata.Key, "docs/hello.txt")
		is.Equal(metadata.Size, int64(len("hello emulator")))
	})

	t.Run("answers 404 for a missing object", func(t *testing.T) {
		is := is.New(t)

		resp := app.do(t, http.MethodGet, "/api/buckets/"+bucket+"/objects/missing.txt", "", nil)
		is.Equal(resp.StatusCode, http.StatusNotFound)
	})

	t.Run("generates a presigned link that serves the object", func(t *testing.T) {
		is := is.New(t)

		resp := app.do(t, http.MethodGet, "/api/buckets/"+bucket+"/objects/docs/hello.txt/url?expiry=60", "", nil)
		is.Equal(resp.StatusCode, http.StatusOK)
		var link struct {
			URL string `json:"url"`
		}
		is.NoErr(json.Unmarshal(bodyOf(t, resp), &link))

		linked, err := app.s3.Get(link.URL)
		is.NoErr(err)
		defer func() { _ = linked.Body.Close() }()
		is.Equal(linked.StatusCode, http.StatusOK)
		is.Equal(string(bodyOf(t, linked)), "hello emulator")
	})

	t.Run("downloads a folder as a ZIP archive", func(t *testing.T) {
		is := is.New(t)
		app.upload(t, bucket, "zip/a.txt", "a")
		app.upload(t, bucket, "zip/sub/b.txt", "b")

		form := url.Values{"keys": {`["zip/"]`}}
		resp := app.do(t, http.MethodPost, "/api/buckets/"+bucket+"/objects/bulk-download", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
		is.Equal(resp.StatusCode, http.StatusOK)
		is.Equal(resp.Header.Get("Content-Type"), "application/zip")

		body := bodyOf(t, resp)
		archive, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		is.NoErr(err)
		contents := make(map[string]string)
		for _, entry := range archive.File {
			file, err := entry.Open()
			is.NoErr(err)
			data, err := io.ReadAll(file)
			is.NoErr(err)
			is.NoErr(file.Close())
			contents[entry.Name] = string(data)
		}
		is.Equal(contents["zip/a.txt"], "a")
		is.Equal(contents["zip/sub/b.txt"], "b")
	})

	t.Run("deletes objects and folders in bulk", func(t *testing.T) {
		is := is.New(t)

		resp := app.do(t, http.MethodPost, "/api/buckets/"+bucket+"/objects/bulk-delete", "application/json", strings.NewReader(`{"keys":["docs/hello.txt","zip/"]}`))
		is.Equal(resp.StatusCode, http.StatusNoContent)

		for _, key := range []string{"docs/hello.txt", "zip/a.txt", "zip/sub/b.txt"} {
			resp := app.do(t, http.MethodGet, "/api/buckets/"+bucket+"/objects/"+key, "", nil)
			is.Equal(resp.StatusCode, http.StatusNotFound)
		}
	})
}
