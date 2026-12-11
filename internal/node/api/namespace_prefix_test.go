package api_test

import (
	"net/http"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// locatedStore is a store body on endpoint and bucket.
func locatedStore(endpoint, bucket string) string {
	return `{"spec":{"settings":{"remote.endpoint":"` + endpoint + `","remote.bucket":"` + bucket +
		`","remote.materials":` + keyFileMaterials + `},"credential":{"value":"` + testCredential + `"}}}`
}

// A namespace's create is refused, 400 naming spec.settings.remote.prefix
// and writing nothing, when its prefix is, holds or is held by another
// namespace's on the same endpoint and bucket, whichever store states them
// and however the endpoint is spelled; another bucket, another endpoint or a
// sibling prefix is created, and so is a prefix once its namespace is
// deleted. The refusal names the other namespace and its prefix.
func TestNamespacePrefixOverlapRefused(t *testing.T) {
	s := remoteServe(t, entity.RoleOperator)
	first := s.createStore(t, locatedStore("https://s3.example", "b1"))
	taken := s.apiNamespace(t, first, `{"remote.prefix":"a/b/","encrypts":false}`)
	same := s.createStore(t, locatedStore("https://S3.example:443/", "b1"))
	create := func(what, store, prefix string) reply {
		return s.do(t, http.MethodPost, "/api/v1/namespaces",
			`{"spec":{"store":"`+store+`","settings":{"remote.prefix":"`+prefix+`","encrypts":false}}}`, "Idempotency-Key", what)
	}

	for _, tc := range []struct{ name, store, prefix string }{
		{"the same prefix on another store", same, "a/b/"},
		{"the same prefix on the same store", first, "a/b/"},
		{"a prefix holding it", same, "a/"},
		{"a prefix it holds", same, "a/b/c/"},
	} {
		before := s.written(t)
		refusedAs(t, tc.name, create(tc.name, tc.store, tc.prefix),
			http.StatusBadRequest, "invalid", "spec.settings.remote.prefix", taken, `overlaps \"a/b/\"`)
		if after := s.written(t); after != before {
			t.Errorf("%s: the refused create wrote:\n got %s\nwant %s", tc.name, after, before)
		}
	}

	otherBucket := s.createStore(t, locatedStore("https://s3.example", "b2"))
	otherEndpoint := s.createStore(t, locatedStore("https://s3.other", "b1"))
	for _, tc := range []struct{ name, store, prefix string }{
		{"the same prefix in another bucket", otherBucket, "a/b/"},
		{"the same prefix at another endpoint", otherEndpoint, "a/b/"},
		{"a sibling prefix", same, "a/b2/"},
	} {
		if r := create(tc.name, tc.store, tc.prefix); r.status != http.StatusCreated {
			t.Errorf("%s: answered %d %s, want 201", tc.name, r.status, r.body)
		}
	}

	if r := s.do(t, http.MethodDelete, "/api/v1/namespaces/"+taken, "", "If-Match", `"1"`, "Idempotency-Key", "delete-taken"); r.status != http.StatusOK {
		t.Fatalf("delete the namespace holding a/b/: answered %d %s, want 200", r.status, r.body)
	}
	if r := create("after the deletion", same, "a/b/"); r.status != http.StatusCreated {
		t.Errorf("the prefix of a deleted namespace: answered %d %s, want 201", r.status, r.body)
	}

	// A stored row that is present but no string is refused as corrupt,
	// never skipped: a bucket row of another namespace's store, read when
	// the prefixes overlap, and then any namespace's prefix row, which
	// refuses every create until it is repaired.
	third := s.createStore(t, locatedStore("https://s3.example", "b3"))
	s.apiNamespace(t, third, `{"remote.prefix":"d/","encrypts":false}`)
	s.putSetting(t, storeAt(idOf(t, third)), "remote.bucket", `1`)
	refusedAs(t, "a bucket row that is no string", create("corrupt bucket", same, "d/"), http.StatusInternalServerError, "corrupt", "")
	ns := s.apiNamespace(t, first, `{"remote.prefix":"c/","encrypts":false}`)
	s.putSetting(t, namespaceAt(idOf(t, ns)), "remote.prefix", `{"x":1}`)
	refusedAs(t, "a prefix row that is no string", create("corrupt prefix", same, "c/"), http.StatusInternalServerError, "corrupt", "")
}
