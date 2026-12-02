package s3fault

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
)

// HoldNewKeys holds each key put through the transport out of the first
// listing walks that would list it, as a service whose listings lag its
// writes would. A walk is the ListObjectsV2 replies up to one that is not
// truncated, so a held key stays out of every page of it. Each key is counted
// on its own, from the put that first sends it; a key a listing has already
// shown is never held, as a lagging listing never takes one back. Every
// other key stays in the reply, in its place.
//
// decision: the effect learns a key only from a put its rule selects, so it
// is injected under the zero Rule, which selects the puts and the listings
// alike. Under Rule{Op: "ListObjectsV2"} it holds nothing, and a KeyPrefix
// selects no listing, whose key is "". A hold of the first keys a listing
// shows, needing no puts, is the upgrade if a row must scope it.
//
// decision: a truncated page is never left without a key, since a walk that
// resumes after the last key shown would have none to resume from: when every
// key of one is held, its last is shown, and so never held again.
func HoldNewKeys(listings int) Effect {
	return &holdNewKeys{listings: listings, left: map[string]int{}, shown: map[string]bool{}, walk: map[string]bool{}}
}

// ponytail: one walk at a time. Two concurrent walks share the set of keys
// held in the current one, and the first to end spends the holds of both;
// key the set by the walk's prefix and continuation once a test walks
// concurrently.
type holdNewKeys struct {
	listings int

	mu    sync.Mutex
	left  map[string]int  // each key put, and how many more walks hold it out
	shown map[string]bool // each key a listing has shown
	walk  map[string]bool // the keys held out of the current walk so far
}

// before learns a put's key as it is sent, so a listing that races the put's
// reply holds it too.
func (h *holdNewKeys) before(req *http.Request, op, _ string) (*http.Request, *http.Response) {
	if op != "PutObject" {
		return req, nil
	}
	key := keyOf(req.URL.Path)
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, put := h.left[key]; !put && !h.shown[key] {
		h.left[key] = h.listings
		return req.WithContext(context.WithValue(req.Context(), h, true)), nil
	}
	return req, nil
}

func (h *holdNewKeys) after(resp *http.Response) (*http.Response, error) {
	req := resp.Request
	switch op := awsmiddleware.GetOperationName(req.Context()); {
	case op == "PutObject":
		if resp.StatusCode/100 != 2 && req.Context().Value(h) != nil {
			h.mu.Lock()
			delete(h.left, keyOf(req.URL.Path)) // refused: nothing new was stored
			h.mu.Unlock()
		}
	case op == "ListObjectsV2" && resp.StatusCode == http.StatusOK:
		// ponytail: the reply's KeyCount still counts the keys held out,
		// which the store never reads. Re-encode the reply through
		// encoding/xml once a consumer reads KeyCount.
		return rewriteBody(resp, func(body []byte) ([]byte, error) {
			var keys []string
			if _, err := dropElements(body, "Contents", func(key string) bool {
				keys = append(keys, key)
				return false
			}); err != nil {
				return body, nil // a listing that does not parse reaches the client as it is
			}
			truncated := bytes.Contains(body, []byte("<IsTruncated>true</IsTruncated>"))
			h.mu.Lock()
			defer h.mu.Unlock()
			held := map[string]bool{}
			for _, key := range keys {
				held[key] = h.left[key] > 0
			}
			if truncated && len(keys) > 0 && !slices.ContainsFunc(keys, func(k string) bool { return !held[k] }) {
				held[keys[len(keys)-1]] = false
			}
			for _, key := range keys {
				if held[key] {
					h.walk[key] = true
				} else {
					h.shown[key] = true
					delete(h.left, key)
				}
			}
			if !truncated {
				for key := range h.walk {
					if h.left[key]--; h.left[key] <= 0 {
						delete(h.left, key)
					}
				}
				clear(h.walk)
			}
			return dropElements(body, "Contents", func(key string) bool { return held[key] })
		})
	}
	return resp, nil
}

// FailBatchKey refuses key inside a DeleteObjects batch with code, and lets the
// service delete every other key in it. A batch that does not hold key passes
// as it is, though it counts against the rule's Times. It matches by key
// alone, so it fits an unversioned batch that names each key once. Under a
// Rule with a KeyPrefix it never acts, since a batch delete's key is "".
//
// decision: the key is refused for real. It is taken out of the request,
// whose checksum is recomputed as a Content-MD5, so the service never deletes
// it, and an Error entry for it is added to the service's reply. Rewriting
// the reply alone would report refused a key the service deleted; dropping
// the key without an entry would send a reply no service sends with Quiet
// false. The request New sends no longer matches its signature, which holds
// only for a service that checks none, as LocalStack does not; Target.New
// signs it again.
//
// decision: a batch of key alone is not sent, since no batch would be left,
// and is answered 200 with a DeleteResult holding only key's Error entry,
// the reply a service gives a batch whose one key it refuses. It is the one
// success-status reply s3fault writes in the service's place; it reports
// nothing done, so no test can read a change the service did not make.
func FailBatchKey(key, code string) Effect { return &failBatchKey{key: key, code: code} }

type failBatchKey struct{ key, code string }

func (f *failBatchKey) before(req *http.Request, op, _ string) (*http.Request, *http.Response) {
	if op != "DeleteObjects" || req.Body == nil {
		return req, nil
	}
	body, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	var rest []byte
	keys, refused := 0, 0
	if err == nil {
		rest, err = dropElements(body, "Object", func(k string) bool {
			keys++
			if k != f.key {
				return false
			}
			refused++
			return true
		})
	}
	switch {
	case err != nil:
		panic(fmt.Sprintf("s3fault: FailBatchKey cannot read the DeleteObjects request: %v", err))
	case refused == 0:
		return withBody(req.Context(), req, body), nil
	case refused == keys:
		return req, f.lone()
	}
	// The service checks the checksum the SDK sent, of whichever algorithm,
	// against the body it gets; one Content-MD5 of the new body replaces it.
	sent := withBody(context.WithValue(req.Context(), f, true), req, rest)
	for name := range sent.Header {
		if strings.HasPrefix(name, "X-Amz-Checksum-") {
			sent.Header.Del(name)
		}
	}
	sum := md5.Sum(rest)
	sent.Header.Set("Content-Md5", base64.StdEncoding.EncodeToString(sum[:]))
	return sent, nil
}

// lone is the reply to a batch whose every key is f's.
func (f *failBatchKey) lone() *http.Response {
	body, _ := xml.Marshal(struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ DeleteResult"`
		Error   struct{ Key, Code, Message string }
	}{Error: struct{ Key, Code, Message string }{f.key, f.code, "refused by s3fault"}})
	body = append([]byte(xml.Header), body...)
	return &http.Response{
		Status:        "200 OK",
		StatusCode:    http.StatusOK,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Type": {"application/xml"}, "Content-Length": {strconv.Itoa(len(body))}},
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

func (f *failBatchKey) after(resp *http.Response) (*http.Response, error) {
	if resp.Request.Context().Value(f) == nil || resp.StatusCode != http.StatusOK {
		return resp, nil
	}
	return rewriteBody(resp, func(body []byte) ([]byte, error) {
		end := bytes.LastIndex(body, []byte("</DeleteResult>"))
		if end < 0 {
			return nil, fmt.Errorf("s3fault: FailBatchKey: the DeleteObjects reply holds no DeleteResult: %.200q", body)
		}
		entry, err := xml.Marshal(struct {
			XMLName            xml.Name `xml:"Error"`
			Key, Code, Message string
		}{Key: f.key, Code: f.code, Message: "refused by s3fault"})
		return slices.Concat(body[:end], entry, body[end:]), err
	})
}

// dropElements returns body less each element named name directly under its
// root whose Key drop reports true for, with every other byte as it was.
func dropElements(body []byte, name string, drop func(key string) bool) (out []byte, err error) {
	d := xml.NewDecoder(bytes.NewReader(body))
	var last int64
	depth := 0
	for {
		start := d.InputOffset()
		tok, err := d.Token()
		if err == io.EOF {
			return append(out, body[last:]...), nil
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if depth != 1 || t.Name.Local != name {
				depth++
				continue
			}
			var el struct{ Key string }
			if err := d.DecodeElement(&el, &t); err != nil {
				return nil, err
			}
			if drop(el.Key) {
				out = append(out, body[last:start]...)
				last = d.InputOffset()
			}
		case xml.EndElement:
			depth--
		}
	}
}

// rewriteBody replaces resp's body with what edit makes of it, and its length
// to match.
func rewriteBody(resp *http.Response, edit func([]byte) ([]byte, error)) (*http.Response, error) {
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err == nil {
		body, err = edit(body)
	}
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return resp, nil
}

// withBody is a clone of req under ctx that sends body.
func withBody(ctx context.Context, req *http.Request, body []byte) *http.Request {
	out := req.Clone(ctx)
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	out.ContentLength = int64(len(body))
	return out
}
