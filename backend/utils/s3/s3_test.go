package s3

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"oneimg/backend/models"
	"oneimg/backend/utils/storageobject"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

func TestClientCacheHitMissInvalidateBypassAndLRU(t *testing.T) {
	cache := NewClientCache(2)

	bucket1 := models.Buckets{
		Id:   10,
		Type: "s3",
		Config: map[string]any{
			"s3_endpoint":   "https://s3.example.test",
			"s3_bucket":     "media",
			"s3_access_key": "ak-1",
			"s3_secret_key": "sk-secret-value-1",
		},
	}

	c1, err := cache.GetForBucket(bucket1)
	if err != nil {
		t.Fatalf("GetForBucket(1): %v", err)
	}
	c2, err := cache.GetForBucket(bucket1)
	if err != nil {
		t.Fatalf("GetForBucket(1 again): %v", err)
	}
	if c1 != c2 {
		t.Fatal("expected identical cached *awss3.Client pointer on cache hit")
	}

	// Verify plaintext secret is never present in cache keys.
	cache.mu.Lock()
	for k := range cache.entries {
		if strings.Contains(k.fingerprint, "sk-secret-value-1") || strings.Contains(k.fingerprint, "ak-1") {
			cache.mu.Unlock()
			t.Fatalf("cache key leaked secret material: %q", k.fingerprint)
		}
	}
	cache.mu.Unlock()

	// Config change produces a different client instance.
	bucket1Changed := models.Buckets{
		Id:   10,
		Type: "s3",
		Config: map[string]any{
			"s3_endpoint":   "https://s3.example.test",
			"s3_bucket":     "media",
			"s3_access_key": "ak-1",
			"s3_secret_key": "sk-secret-value-2",
		},
	}
	c3, err := cache.GetForBucket(bucket1Changed)
	if err != nil {
		t.Fatalf("GetForBucket(changed): %v", err)
	}
	if c3 == c1 {
		t.Fatal("expected cache miss on config change")
	}

	// Invalidate evicts all entries for bucket 10.
	cache.Invalidate(10)
	if cache.Len() != 0 {
		t.Fatalf("cache.Len() after Invalidate = %d, want 0", cache.Len())
	}
	c4, err := cache.GetForBucket(bucket1)
	if err != nil {
		t.Fatalf("GetForBucket(after invalidate): %v", err)
	}
	if c4 == c1 {
		t.Fatal("expected fresh client after Invalidate")
	}

	// bucket.Id == 0 bypasses cache completely.
	unsaved := bucket1
	unsaved.Id = 0
	u1, err := cache.GetForBucket(unsaved)
	if err != nil {
		t.Fatalf("GetForBucket(unsaved 1): %v", err)
	}
	u2, err := cache.GetForBucket(unsaved)
	if err != nil {
		t.Fatalf("GetForBucket(unsaved 2): %v", err)
	}
	if u1 == u2 {
		t.Fatal("expected bucket.Id == 0 to bypass cache")
	}
	if cache.Len() != 1 {
		t.Fatalf("cache.Len() after unsaved calls = %d, want 1", cache.Len())
	}

	// LRU capacity bound (max 2): add bucket 11, touch bucket 10, add bucket 12 -> bucket 11 evicted.
	bucket2 := models.Buckets{
		Id:   11,
		Type: "r2",
		Config: map[string]any{
			"r2_endpoint":   "https://r2.example.test",
			"r2_bucket":     "media2",
			"r2_access_key": "ak-2",
			"r2_secret_key": "sk-2",
		},
	}
	bucket3 := models.Buckets{
		Id:   12,
		Type: "s3",
		Config: map[string]any{
			"s3_endpoint":   "https://s3-3.example.test",
			"s3_bucket":     "media3",
			"s3_access_key": "ak-3",
			"s3_secret_key": "sk-3",
		},
	}
	b2First, err := cache.GetForBucket(bucket2)
	if err != nil {
		t.Fatal(err)
	}
	// Touch bucket 10 so bucket 11 becomes LRU.
	b1Touch, err := cache.GetForBucket(bucket1)
	if err != nil || b1Touch != c4 {
		t.Fatalf("expected bucket 10 hit, err=%v", err)
	}
	if _, err := cache.GetForBucket(bucket3); err != nil {
		t.Fatal(err)
	}
	if cache.Len() != 2 {
		t.Fatalf("cache.Len() = %d, want 2 (LRU cap)", cache.Len())
	}
	b1StillCached, err := cache.GetForBucket(bucket1)
	if err != nil || b1StillCached != c4 {
		t.Fatal("expected recently used bucket 10 to remain cached")
	}
	b2AfterEvict, err := cache.GetForBucket(bucket2)
	if err != nil {
		t.Fatal(err)
	}
	if b2AfterEvict == b2First {
		t.Fatal("expected least-recently-used bucket 11 to be evicted")
	}
}

func TestClientCacheConcurrentSingleflight(t *testing.T) {
	cache := NewClientCache(16)
	bucket := models.Buckets{
		Id:   99,
		Type: "s3",
		Config: map[string]any{
			"s3_endpoint":   "https://s3.example.test",
			"s3_bucket":     "b",
			"s3_access_key": "ak",
			"s3_secret_key": "sk",
		},
	}

	const goroutines = 16
	clients := make([]*awss3.Client, goroutines)
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c, err := cache.GetForBucket(bucket)
			if err != nil {
				t.Errorf("GetForBucket: %v", err)
				return
			}
			clients[idx] = c
		}(i)
	}
	wg.Wait()

	for i := 1; i < goroutines; i++ {
		if clients[i] != clients[0] {
			t.Fatalf("goroutine %d got different client pointer", i)
		}
	}
}

func TestExplicitAWSConfigIgnoresEnvAndUsesConfiguredRegion(t *testing.T) {
	t.Setenv("AWS_REGION", "ap-southeast-9")
	t.Setenv("AWS_DEFAULT_REGION", "eu-central-9")
	t.Setenv("AWS_ACCESS_KEY_ID", "env-access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "env-secret-key")
	t.Setenv("AWS_ENDPOINT_URL", "https://should-be-ignored.invalid")

	cases := []struct {
		name       string
		bucketType string
		regionKey  string
		regionVal  string
		wantRegion string
		wantAK     string
	}{
		{name: "s3 default region", bucketType: "s3", wantRegion: "us-east-1", wantAK: "bucket-ak-s3"},
		{name: "s3 custom region", bucketType: "s3", regionKey: "s3_region", regionVal: "ap-northeast-1", wantRegion: "ap-northeast-1", wantAK: "bucket-ak-s3-custom"},
		{name: "r2 default region", bucketType: "r2", wantRegion: "auto", wantAK: "bucket-ak-r2"},
		{name: "r2 custom region", bucketType: "r2", regionKey: "r2_region", regionVal: "weur", wantRegion: "weur", wantAK: "bucket-ak-r2-custom"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotAuth, gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth = r.Header.Get("Authorization")
				gotPath = r.URL.Path
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			cfg := map[string]any{
				tc.bucketType + "_endpoint":   srv.URL,
				tc.bucketType + "_bucket":     "mybucket",
				tc.bucketType + "_access_key": tc.wantAK,
				tc.bucketType + "_secret_key": "bucket-sk",
			}
			if tc.regionKey != "" {
				cfg[tc.regionKey] = tc.regionVal
			}

			client, err := NewS3Client(models.Settings{}, models.Buckets{
				Id:     0,
				Type:   tc.bucketType,
				Config: cfg,
			})
			if err != nil {
				t.Fatalf("NewS3Client: %v", err)
			}
			_, err = client.HeadObject(context.Background(), &awss3.HeadObjectInput{
				Bucket: aws.String("mybucket"),
				Key:    aws.String("uploads/test.png"),
			})
			if err != nil {
				t.Fatalf("HeadObject: %v", err)
			}

			if gotPath != "/mybucket/uploads/test.png" {
				t.Fatalf("request path = %q, want /mybucket/uploads/test.png", gotPath)
			}
			wantCredPrefix := fmt.Sprintf("Credential=%s/", tc.wantAK)
			wantRegionSegment := fmt.Sprintf("/%s/s3/aws4_request", tc.wantRegion)
			if !strings.Contains(gotAuth, wantCredPrefix) {
				t.Fatalf("Authorization %q missing %q (env credentials leaked?)", gotAuth, wantCredPrefix)
			}
			if !strings.Contains(gotAuth, wantRegionSegment) {
				t.Fatalf("Authorization %q missing region segment %q", gotAuth, wantRegionSegment)
			}
			if strings.Contains(gotAuth, "env-access-key") || strings.Contains(gotAuth, "ap-southeast-9") {
				t.Fatalf("Authorization %q leaked AWS_* environment variables", gotAuth)
			}
		})
	}
}

func TestClassifyPutError(t *testing.T) {
	httpErr := func(code int, apiCode string) error {
		var inner error = errors.New("http error")
		if apiCode != "" {
			inner = &smithy.GenericAPIError{Code: apiCode, Message: apiCode}
		}
		return &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: code}},
			Err:      inner,
		}
	}

	if err := ClassifyPutError(nil); err != nil {
		t.Fatalf("nil => %v", err)
	}

	// Conflicts
	for _, err := range []error{
		httpErr(http.StatusPreconditionFailed, "PreconditionFailed"),
		httpErr(http.StatusConflict, "ConditionalRequestConflict"),
	} {
		got := ClassifyPutError(err)
		if !errors.Is(got, storageobject.ErrConflict) {
			t.Fatalf("ClassifyPutError(%v) = %v, want ErrConflict", err, got)
		}
		if errors.Is(got, storageobject.ErrOutcomeUncertain) {
			t.Fatalf("conflict error must not wrap ErrOutcomeUncertain: %v", got)
		}
	}

	// Explicit non-write 4xx -> regular error, NOT ErrOutcomeUncertain
	for _, tc := range []struct {
		code    int
		apiCode string
	}{
		{http.StatusBadRequest, "InvalidRequest"},
		{http.StatusUnauthorized, "InvalidAccessKeyId"},
		{http.StatusForbidden, "AccessDenied"},
		{http.StatusNotFound, "NoSuchBucket"},
		{http.StatusMethodNotAllowed, "MethodNotAllowed"},
		{http.StatusLengthRequired, "MissingContentLength"},
		{http.StatusRequestEntityTooLarge, "EntityTooLarge"},
		{http.StatusUnprocessableEntity, "UnprocessableEntity"},
	} {
		got := ClassifyPutError(httpErr(tc.code, tc.apiCode))
		if got == nil {
			t.Fatalf("HTTP %d => nil, want error", tc.code)
		}
		if errors.Is(got, storageobject.ErrOutcomeUncertain) || errors.Is(got, storageobject.ErrConflict) {
			t.Fatalf("HTTP %d (%s) => %v, must be regular error (not uncertain/conflict)", tc.code, tc.apiCode, got)
		}
	}

	// 408, 429, 5xx, network errors -> ErrOutcomeUncertain
	for _, err := range []error{
		httpErr(http.StatusRequestTimeout, "RequestTimeout"),
		httpErr(http.StatusTooManyRequests, "SlowDown"),
		httpErr(http.StatusInternalServerError, "InternalError"),
		httpErr(http.StatusNotImplemented, "NotImplemented"),
		httpErr(http.StatusServiceUnavailable, "ServiceUnavailable"),
		errors.New("connection reset by peer"),
	} {
		got := ClassifyPutError(err)
		if !errors.Is(got, storageobject.ErrOutcomeUncertain) {
			t.Fatalf("ClassifyPutError(%v) = %v, want ErrOutcomeUncertain", err, got)
		}
	}
}
