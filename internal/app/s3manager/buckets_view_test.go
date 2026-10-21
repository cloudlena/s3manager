package s3manager_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudlena/s3manager/internal/app/s3manager"
	"github.com/cloudlena/s3manager/internal/app/s3manager/auth"
	"github.com/cloudlena/s3manager/internal/app/s3manager/mocks"
	"github.com/gorilla/mux"
	"github.com/matryer/is"
	"github.com/minio/minio-go/v7"
)

func TestHandleBucketsView(t *testing.T) {
	t.Parallel()

	cases := []struct {
		it                   string
		instanceName         string
		bucketNames          []string
		configuredBuckets    []string
		listBucketsFunc      func(context.Context) ([]minio.BucketInfo, error)
		expectedStatusCode   int
		expectedBodyContains string
		unexpectedInBody     []string
		expectedCount        map[string]int
	}{
		{
			it:           "renders a list of buckets",
			instanceName: "primary",
			listBucketsFunc: func(context.Context) ([]minio.BucketInfo, error) {
				return []minio.BucketInfo{{Name: "BUCKET-NAME"}}, nil
			},
			expectedStatusCode:   http.StatusOK,
			expectedBodyContains: "BUCKET-NAME",
		},
		{
			it:           "renders placeholder if no buckets",
			instanceName: "primary",
			listBucketsFunc: func(context.Context) ([]minio.BucketInfo, error) {
				return []minio.BucketInfo{}, nil
			},
			expectedStatusCode:   http.StatusOK,
			expectedBodyContains: "No buckets yet",
		},
		{
			it:           "only renders the configured bucket",
			instanceName: "primary",
			bucketNames:  []string{"BUCKET-NAME"},
			listBucketsFunc: func(context.Context) ([]minio.BucketInfo, error) {
				return []minio.BucketInfo{{Name: "BUCKET-NAME"}, {Name: "OTHER-BUCKET"}}, nil
			},
			expectedStatusCode:   http.StatusOK,
			expectedBodyContains: "BUCKET-NAME",
			unexpectedInBody:     []string{"OTHER-BUCKET"},
		},
		{
			it:           "only renders the configured buckets from a list",
			instanceName: "primary",
			bucketNames:  []string{"BUCKET-NAME", "THIRD-BUCKET"},
			listBucketsFunc: func(context.Context) ([]minio.BucketInfo, error) {
				return []minio.BucketInfo{{Name: "BUCKET-NAME"}, {Name: "OTHER-BUCKET"}, {Name: "THIRD-BUCKET"}}, nil
			},
			expectedStatusCode:   http.StatusOK,
			expectedBodyContains: "THIRD-BUCKET",
			unexpectedInBody:     []string{"OTHER-BUCKET"},
		},
		{
			it:           "shows an error message if the instance is unreachable",
			instanceName: "primary",
			listBucketsFunc: func(context.Context) ([]minio.BucketInfo, error) {
				return nil, errS3
			},
			expectedStatusCode:   http.StatusOK,
			expectedBodyContains: "Unable to connect to S3 instance",
		},
		{
			it:                "adds configured buckets to the listed ones",
			instanceName:      "primary",
			configuredBuckets: []string{"LISTED-BUCKET", "PUBLIC-BUCKET"},
			listBucketsFunc: func(context.Context) ([]minio.BucketInfo, error) {
				return []minio.BucketInfo{{Name: "LISTED-BUCKET", CreationDate: time.Date(2024, 1, 2, 12, 0, 0, 0, time.UTC)}}, nil
			},
			expectedStatusCode:   http.StatusOK,
			expectedBodyContains: "PUBLIC-BUCKET",
			// The listed bucket is shown once, with its date, and the
			// configured one without a date it doesn't have.
			expectedCount: map[string]int{"LISTED-BUCKET</h6>": 1, "Created ": 1},
		},
		{
			it:                "shows configured buckets if the instance refuses to list buckets",
			instanceName:      "primary",
			configuredBuckets: []string{"PUBLIC-BUCKET"},
			listBucketsFunc: func(context.Context) ([]minio.BucketInfo, error) {
				return nil, errS3
			},
			expectedStatusCode:   http.StatusOK,
			expectedBodyContains: "PUBLIC-BUCKET",
			unexpectedInBody:     []string{"Unable to connect to S3 instance"},
		},
		{
			it:           "returns not found for an unknown instance",
			instanceName: "unknown",
			listBucketsFunc: func(context.Context) ([]minio.BucketInfo, error) {
				return nil, nil
			},
			expectedStatusCode:   http.StatusNotFound,
			expectedBodyContains: "Instance not found",
		},
	}

	for _, tc := range cases {
		t.Run(tc.it, func(t *testing.T) {
			t.Parallel()
			is := is.New(t)

			s3 := &mocks.S3Mock{ListBucketsFunc: tc.listBucketsFunc}
			instances := s3manager.S3Instances{{ID: "1", Name: "primary", Client: s3, Buckets: tc.configuredBuckets}}
			templates := os.DirFS(filepath.Join("..", "..", "..", "web", "template"))

			r := mux.NewRouter()
			r.Handle("/{instance}/buckets", s3manager.HandleBucketsView(instances, templates, s3manager.Options{
				AllowDelete: true,
				BucketNames: tc.bucketNames,
			})).Methods(http.MethodGet)

			ts := httptest.NewServer(r)
			defer ts.Close()

			resp, err := http.Get(ts.URL + "/" + tc.instanceName + "/buckets")
			is.NoErr(err)
			defer func() {
				err = resp.Body.Close()
				is.NoErr(err)
			}()
			body, err := io.ReadAll(resp.Body)
			is.NoErr(err)

			is.Equal(tc.expectedStatusCode, resp.StatusCode)                 // status code
			is.True(strings.Contains(string(body), tc.expectedBodyContains)) // body
			for _, unexpected := range tc.unexpectedInBody {
				is.True(!strings.Contains(string(body), unexpected)) // unexpected body content
			}
			for text, count := range tc.expectedCount {
				is.Equal(count, strings.Count(string(body), text)) // occurrences of text
			}
		})
	}
}

func TestHandleBucketsViewCreateBucketNeedsWriter(t *testing.T) {
	for _, role := range []auth.Role{auth.RoleNone, auth.RoleViewer, auth.RoleWriter} {
		t.Run(fmt.Sprintf("role %d", role), func(t *testing.T) {
			is := is.New(t)

			s3 := &mocks.S3Mock{
				ListBucketsFunc: func(context.Context) ([]minio.BucketInfo, error) {
					return []minio.BucketInfo{{Name: "BUCKET-NAME"}}, nil
				},
			}
			instances := s3manager.S3Instances{{ID: "1", Name: "primary", Client: s3}}
			templates := os.DirFS(filepath.Join("..", "..", "..", "web", "template"))

			r := mux.NewRouter()
			r.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					next.ServeHTTP(w, req.WithContext(auth.WithIdentity(req.Context(), &auth.Identity{Role: role})))
				})
			})
			r.Handle("/{instance}/buckets", s3manager.HandleBucketsView(instances, templates, s3manager.Options{})).Methods(http.MethodGet)

			ts := httptest.NewServer(r)
			defer ts.Close()

			resp, err := http.Get(ts.URL + "/primary/buckets")
			is.NoErr(err)
			defer func() {
				err = resp.Body.Close()
				is.NoErr(err)
			}()
			body, err := io.ReadAll(resp.Body)
			is.NoErr(err)

			is.Equal(resp.StatusCode, http.StatusOK)                                                             // status code
			is.Equal(strings.Contains(string(body), `data-ui="#dialog-create-bucket"`), role == auth.RoleWriter) // create bucket offered to writers only
		})
	}
}
