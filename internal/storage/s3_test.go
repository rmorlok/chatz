package storage

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/config"
)

func TestStoreScopesAndSignsRequests(t *testing.T) {
	const conversation = "cnv_7Ks9mPqR2xvN3bXY"
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Regexp(t, "^/private/chatz/"+conversation+"/[A-Z2-7]{26,}$", r.URL.Path)
		assert.Contains(t, r.Header.Get("Authorization"), "Credential=test-key/")
		assert.Empty(t, r.Header.Get("X-Amz-Acl"))
		switch r.Method {
		case http.MethodPut:
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.Equal(t, "body", string(body))
		case http.MethodGet:
			http.Error(w, "private-error", http.StatusForbidden)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	store, err := New(t.Context(), config.Storage{
		Region: "us-east-1", Bucket: "private", Endpoint: config.Value(srv.URL), PathStyle: true,
		Credentials: &config.StorageCredentials{AccessKey: "test-key", SecretKey: "test-secret"},
	})
	require.NoError(t, err)
	defer store.Close()
	require.Zero(t, requests.Load(), "creating the client should not touch the bucket")

	first, err := store.Put(t.Context(), conversation, strings.NewReader("body"))
	require.NoError(t, err)
	second, err := store.Put(t.Context(), conversation, strings.NewReader("body"))
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	_, err = store.Open(t.Context(), conversation, first)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private-error")
	require.NotContains(t, err.Error(), first)
	require.NoError(t, store.Delete(t.Context(), conversation, first))

	for _, invalid := range []string{"", ".", "..", "/other", "prefix/" + first, "../" + first, "cnv_short"} {
		require.Error(t, store.Delete(t.Context(), invalid, first))
		require.Error(t, store.Delete(t.Context(), conversation, invalid))
	}
	require.EqualValues(t, 4, requests.Load())
}
