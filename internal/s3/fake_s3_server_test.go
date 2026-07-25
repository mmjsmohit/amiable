package s3

import (
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
)

// fakeS3Server is a minimal in-memory S3-compatible HTTP server used to
// exercise the S3 client methods without any real AWS/network dependency.
// It supports just enough of the S3 REST API surface for this package's
// PutObject/GetObject/HeadObject/DeleteObject/ListObjectsV2/DeleteObjects
// calls.
type fakeS3Server struct {
	t   *testing.T
	srv *httptest.Server

	mu      sync.Mutex
	objects map[string][]byte
}

func newFakeS3Server(t *testing.T) *fakeS3Server {
	t.Helper()
	f := &fakeS3Server{
		t:       t,
		objects: make(map[string][]byte),
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeS3Server) URL() string {
	return f.srv.URL
}

func (f *fakeS3Server) PutObject(key string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = data
}

func (f *fakeS3Server) GetObject(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.objects[key]
	return data, ok
}

// keyFromPath extracts the S3 object key from a path-style request URL of
// the form /<bucket>/<key...>.
func keyFromPath(path string) string {
	path = strings.TrimPrefix(path, "/")
	parts := strings.SplitN(path, "/", 2)
	if len(parts) < 2 {
		return ""
	}
	unescaped, err := url.PathUnescape(parts[1])
	if err != nil {
		return parts[1]
	}
	return unescaped
}

type listBucketResult struct {
	XMLName  xml.Name          `xml:"ListBucketResult"`
	Xmlns    string            `xml:"xmlns,attr"`
	Name     string            `xml:"Name"`
	Prefix   string            `xml:"Prefix"`
	KeyCount int               `xml:"KeyCount"`
	MaxKeys  int               `xml:"MaxKeys"`
	IsTrunc  bool              `xml:"IsTruncated"`
	Contents []listBucketEntry `xml:"Contents"`
}

type listBucketEntry struct {
	Key  string `xml:"Key"`
	Size int64  `xml:"Size"`
}

type deleteObjectsRequest struct {
	XMLName xml.Name `xml:"Delete"`
	Objects []struct {
		Key string `xml:"Key"`
	} `xml:"Object"`
}

type deleteResult struct {
	XMLName xml.Name `xml:"DeleteResult"`
	Xmlns   string   `xml:"xmlns,attr"`
	Deleted []struct {
		Key string `xml:"Key"`
	} `xml:"Deleted"`
}

func writeXML(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	w.Write([]byte(xml.Header))
	enc := xml.NewEncoder(w)
	_ = enc.Encode(v)
}

func writeS3Error(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	w.Write([]byte(xml.Header))
	w.Write([]byte(`<Error><Code>` + code + `</Code><Message>` + message + `</Message><RequestId>test-request-id</RequestId><HostId>test-host-id</HostId></Error>`))
}

func (f *fakeS3Server) handle(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()

	// ListObjectsV2: GET /<bucket>?list-type=2&prefix=...
	if r.Method == http.MethodGet && query.Get("list-type") == "2" {
		prefix := query.Get("prefix")
		f.mu.Lock()
		var entries []listBucketEntry
		for k, v := range f.objects {
			if strings.HasPrefix(k, prefix) {
				entries = append(entries, listBucketEntry{Key: k, Size: int64(len(v))})
			}
		}
		f.mu.Unlock()
		sort.Slice(entries, func(i, j int) bool { return entries[i].Key < entries[j].Key })

		result := listBucketResult{
			Xmlns:    "http://s3.amazonaws.com/doc/2006-03-01/",
			Name:     "test-bucket",
			Prefix:   prefix,
			KeyCount: len(entries),
			MaxKeys:  1000,
			IsTrunc:  false,
			Contents: entries,
		}
		writeXML(w, http.StatusOK, result)
		return
	}

	// DeleteObjects: POST /<bucket>?delete
	if r.Method == http.MethodPost {
		if _, ok := query["delete"]; ok {
			body, _ := io.ReadAll(r.Body)
			var req deleteObjectsRequest
			_ = xml.Unmarshal(body, &req)

			f.mu.Lock()
			var deleted deleteResult
			deleted.Xmlns = "http://s3.amazonaws.com/doc/2006-03-01/"
			for _, obj := range req.Objects {
				delete(f.objects, obj.Key)
				deleted.Deleted = append(deleted.Deleted, struct {
					Key string `xml:"Key"`
				}{Key: obj.Key})
			}
			f.mu.Unlock()

			writeXML(w, http.StatusOK, deleted)
			return
		}
	}

	key := keyFromPath(r.URL.Path)

	switch r.Method {
	case http.MethodPut:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeS3Error(w, http.StatusInternalServerError, "InternalError", "failed to read body")
			return
		}
		f.PutObject(key, body)
		w.WriteHeader(http.StatusOK)

	case http.MethodGet:
		data, ok := f.GetObject(key)
		if !ok {
			writeS3Error(w, http.StatusNotFound, "NoSuchKey", "The specified key does not exist.")
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		w.Write(data)

	case http.MethodHead:
		data, ok := f.GetObject(key)
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", itoa(len(data)))
		w.WriteHeader(http.StatusOK)

	case http.MethodDelete:
		f.mu.Lock()
		_, existed := f.objects[key]
		delete(f.objects, key)
		f.mu.Unlock()
		_ = existed
		// S3 returns 204 for DeleteObject regardless of whether the key existed.
		w.WriteHeader(http.StatusNoContent)

	default:
		writeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "method not allowed")
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
