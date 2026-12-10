package sync_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/danhper/isess/internal/config"
	"github.com/danhper/isess/internal/model"
	"github.com/danhper/isess/internal/store"
	isync "github.com/danhper/isess/internal/sync"
)

type mockS3Server struct {
	mu           sync.Mutex
	buckets      map[string]map[string]mockS3Object
	accessKey    string
	secretKey    string
	region       string
	basePath     string
	maxListKeys  int
	virtualHost  bool
	failNext     int
	failStatus   int
	wrongRegion  string
	requestCount int
}

type mockS3Object struct {
	data    []byte
	modTime time.Time
}

func newMockS3Server(bucket, region, accessKey, secretKey string) *mockS3Server {
	return &mockS3Server{
		buckets: map[string]map[string]mockS3Object{
			bucket: {},
		},
		accessKey:   accessKey,
		secretKey:   secretKey,
		region:      region,
		maxListKeys: 2,
	}
}

func (m *mockS3Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	m.mu.Lock()
	m.requestCount++
	if m.failNext > 0 {
		m.failNext--
		status := m.failStatus
		if status == 0 {
			status = http.StatusServiceUnavailable
		}
		m.mu.Unlock()
		writeMockS3Error(w, status, "SlowDown", "Please reduce your request rate.", "")
		return
	}
	if m.wrongRegion != "" {
		want := m.wrongRegion
		m.mu.Unlock()
		w.Header().Set("X-Amz-Bucket-Region", want)
		writeMockS3Error(w, http.StatusMovedPermanently, "PermanentRedirect", "The bucket you are attempting to access must be addressed using the specified endpoint.", want)
		return
	}
	m.mu.Unlock()

	if err := m.verifySigV4(r, body); err != nil {
		writeMockS3Error(w, http.StatusForbidden, "SignatureDoesNotMatch", err.Error(), "")
		return
	}

	bucket, key, ok := m.extractBucketAndKey(r)
	if !ok || bucket == "" {
		writeMockS3Error(w, http.StatusBadRequest, "InvalidRequest", "missing bucket", "")
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	objs, exists := m.buckets[bucket]
	if !exists {
		writeMockS3Error(w, http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist.", "")
		return
	}

	switch r.Method {
	case http.MethodGet:
		if r.URL.Query().Get("list-type") == "2" && key == "" {
			m.handleListV2(w, r, objs)
			return
		}
		obj, found := objs[key]
		if !found {
			writeMockS3Error(w, http.StatusNotFound, "NoSuchKey", "The specified key does not exist.", "")
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(obj.data)

	case http.MethodPut:
		cp := make([]byte, len(body))
		copy(cp, body)
		objs[key] = mockS3Object{
			data:    cp,
			modTime: time.Now().UTC(),
		}
		w.WriteHeader(http.StatusOK)

	case http.MethodDelete:
		delete(objs, key)
		w.WriteHeader(http.StatusNoContent)

	default:
		writeMockS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "unsupported method", "")
	}
}

func (m *mockS3Server) extractBucketAndKey(r *http.Request) (bucket, key string, ok bool) {
	p := r.URL.Path
	if m.basePath != "" {
		if !strings.HasPrefix(p, m.basePath) {
			return "", "", false
		}
		p = strings.TrimPrefix(p, m.basePath)
	}
	p = strings.TrimPrefix(p, "/")

	if m.virtualHost {
		host := r.Host
		if idx := strings.IndexByte(host, ':'); idx >= 0 {
			host = host[:idx]
		}
		b, _, found := strings.Cut(host, ".")
		if !found {
			return "", "", false
		}
		return b, p, true
	}

	if p == "" {
		return "", "", false
	}
	b, k, _ := strings.Cut(p, "/")
	return b, k, true
}

func (m *mockS3Server) handleListV2(w http.ResponseWriter, r *http.Request, objs map[string]mockS3Object) {
	prefix := r.URL.Query().Get("prefix")
	startIdx := 0
	if tok := r.URL.Query().Get("continuation-token"); tok != "" {
		n, err := strconv.Atoi(tok)
		if err != nil || n < 0 {
			writeMockS3Error(w, http.StatusBadRequest, "InvalidArgument", "invalid continuation-token", "")
			return
		}
		startIdx = n
	}

	var keys []string
	for k := range objs {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	if startIdx > len(keys) {
		startIdx = len(keys)
	}
	endIdx := len(keys)
	truncated := false
	nextToken := ""
	if m.maxListKeys > 0 && startIdx+m.maxListKeys < len(keys) {
		endIdx = startIdx + m.maxListKeys
		truncated = true
		nextToken = strconv.Itoa(endIdx)
	}

	type xmlObj struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		Size         int64  `xml:"Size"`
	}
	type xmlRes struct {
		XMLName               xml.Name `xml:"ListBucketResult"`
		IsTruncated           bool     `xml:"IsTruncated"`
		NextContinuationToken string   `xml:"NextContinuationToken,omitempty"`
		Contents              []xmlObj `xml:"Contents"`
	}

	res := xmlRes{
		IsTruncated:           truncated,
		NextContinuationToken: nextToken,
	}
	for _, k := range keys[startIdx:endIdx] {
		o := objs[k]
		res.Contents = append(res.Contents, xmlObj{
			Key:          k,
			LastModified: o.modTime.UTC().Format(time.RFC3339),
			Size:         int64(len(o.data)),
		})
	}
	out, _ := xml.Marshal(res)
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

func (m *mockS3Server) verifySigV4(r *http.Request, body []byte) error {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") {
		return fmt.Errorf("missing AWS4-HMAC-SHA256 header")
	}
	sum := sha256.Sum256(body)
	wantHash := hex.EncodeToString(sum[:])
	gotHash := r.Header.Get("X-Amz-Content-Sha256")
	if gotHash != wantHash {
		return fmt.Errorf("payload hash mismatch: got %s want %s", gotHash, wantHash)
	}

	fields := make(map[string]string)
	for _, part := range strings.Split(strings.TrimPrefix(auth, "AWS4-HMAC-SHA256 "), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok {
			fields[k] = v
		}
	}
	credParts := strings.Split(fields["Credential"], "/")
	if len(credParts) != 5 {
		return fmt.Errorf("malformed Credential")
	}
	if credParts[0] != m.accessKey {
		return fmt.Errorf("unknown access key %q", credParts[0])
	}
	dateStamp, reqRegion, service, term := credParts[1], credParts[2], credParts[3], credParts[4]
	if reqRegion != m.region || service != "s3" || term != "aws4_request" {
		return fmt.Errorf("scope mismatch: %v", credParts[1:])
	}

	signedHeaders := strings.Split(fields["SignedHeaders"], ";")
	var canonHeaders strings.Builder
	for _, h := range signedHeaders {
		var val string
		if h == "host" {
			val = r.Host
		} else {
			val = strings.Join(r.Header.Values(h), ",")
		}
		canonHeaders.WriteString(h + ":" + strings.TrimSpace(val) + "\n")
	}

	canonURI := r.URL.EscapedPath()
	if canonURI == "" {
		canonURI = "/"
	}
	q := r.URL.Query()
	type qkv struct{ k, v string }
	var qpairs []qkv
	for k, vals := range q {
		for _, v := range vals {
			qpairs = append(qpairs, qkv{mockS3URIEncode(k), mockS3URIEncode(v)})
		}
	}
	sort.Slice(qpairs, func(i, j int) bool {
		if qpairs[i].k != qpairs[j].k {
			return qpairs[i].k < qpairs[j].k
		}
		return qpairs[i].v < qpairs[j].v
	})
	qparts := make([]string, len(qpairs))
	for i, p := range qpairs {
		qparts[i] = p.k + "=" + p.v
	}
	canonQuery := strings.Join(qparts, "&")

	canonReq := strings.Join([]string{
		r.Method,
		canonURI,
		canonQuery,
		canonHeaders.String(),
		fields["SignedHeaders"],
		gotHash,
	}, "\n")
	cHash := sha256.Sum256([]byte(canonReq))
	amzDate := r.Header.Get("X-Amz-Date")
	scope := strings.Join(credParts[1:], "/")
	sts := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(cHash[:]),
	}, "\n")

	hmacFn := func(key []byte, data string) []byte {
		mac := hmac.New(sha256.New, key)
		_, _ = mac.Write([]byte(data))
		return mac.Sum(nil)
	}
	kDate := hmacFn([]byte("AWS4"+m.secretKey), dateStamp)
	kReg := hmacFn(kDate, reqRegion)
	kSvc := hmacFn(kReg, "s3")
	kSign := hmacFn(kSvc, "aws4_request")
	wantSig := hex.EncodeToString(hmacFn(kSign, sts))
	if fields["Signature"] != wantSig {
		return fmt.Errorf("signature mismatch: got %s want %s", fields["Signature"], wantSig)
	}
	return nil
}

func mockS3URIEncode(s string) string {
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			sb.WriteByte(c)
		} else {
			fmt.Fprintf(&sb, "%%%02X", c)
		}
	}
	return sb.String()
}

func writeMockS3Error(w http.ResponseWriter, status int, code, message, region string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	regionTag := ""
	if region != "" {
		regionTag = "<Region>" + region + "</Region>"
	}
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message>%s</Error>`, code, message, regionTag)
}

func TestS3StoreCRUDPrefixPaginationAndErrors(t *testing.T) {
	ctx := context.Background()
	mock := newMockS3Server("test-bucket", "auto", "AK_TEST", "SK_TEST")
	mock.buckets["test-bucket"]["other-app/data.txt"] = mockS3Object{data: []byte("unrelated"), modTime: time.Now()}
	mock.buckets["test-bucket"]["isess/v1/machines/"] = mockS3Object{data: nil, modTime: time.Now()}

	srv := httptest.NewServer(mock)
	defer srv.Close()

	st, err := isync.NewS3Store(ctx, config.S3Config{
		Bucket:          "test-bucket",
		Prefix:          "/isess/",
		Region:          "auto",
		Endpoint:        srv.URL,
		AccessKeyID:     "AK_TEST",
		SecretAccessKey: "SK_TEST",
	}, isync.WithS3RetryConfig(2, time.Millisecond))
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}

	if _, err := st.Get(ctx, "format.json"); !errors.Is(err, isync.ErrNotFound) {
		t.Fatalf("expected sync.ErrNotFound, got %v", err)
	}

	files := map[string]string{
		"format.json":                            `{"version":1}` + "\n",
		"v1/machines/mach-1/deltas/d1.jsonl.gz":  "delta-1",
		"v1/machines/mach-1/deltas/d2.jsonl.gz":  "delta-2",
		"v1/machines/mach-1/deltas/d3.jsonl.gz":  "delta-3",
		"v1/machines/mach-10/deltas/d1.jsonl.gz": "delta-10",
	}
	for k, v := range files {
		if err := st.Put(ctx, k, []byte(v)); err != nil {
			t.Fatalf("Put %s: %v", k, err)
		}
	}

	got, err := st.Get(ctx, "v1/machines/mach-1/deltas/d2.jsonl.gz")
	if err != nil || string(got) != "delta-2" {
		t.Fatalf("Get d2 = (%q, %v), want delta-2", string(got), err)
	}

	all, err := st.List(ctx, "v1/machines")
	if err != nil {
		t.Fatalf("List v1/machines: %v", err)
	}
	if len(all) != 4 {
		t.Fatalf("expected 4 objects under v1/machines, got %d: %+v", len(all), all)
	}

	m1Objs, err := st.List(ctx, "v1/machines/mach-1")
	if err != nil {
		t.Fatalf("List mach-1: %v", err)
	}
	if len(m1Objs) != 3 {
		t.Fatalf("expected 3 objects for mach-1 (excluding mach-10), got %d: %+v", len(m1Objs), m1Objs)
	}
	for _, o := range m1Objs {
		if !strings.HasPrefix(o.Key, "v1/machines/mach-1/") {
			t.Fatalf("unexpected key in mach-1 list: %q", o.Key)
		}
	}

	if err := st.Delete(ctx, "v1/machines/mach-1/deltas/d2.jsonl.gz"); err != nil {
		t.Fatalf("Delete d2: %v", err)
	}
	if err := st.Delete(ctx, "v1/machines/mach-1/deltas/d2.jsonl.gz"); err != nil {
		t.Fatalf("second Delete d2 should be idempotent: %v", err)
	}
	if _, err := st.Get(ctx, "v1/machines/mach-1/deltas/d2.jsonl.gz"); !errors.Is(err, isync.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}

	mock.mu.Lock()
	mock.failNext = 2
	mock.failStatus = http.StatusServiceUnavailable
	mock.mu.Unlock()
	if data, err := st.Get(ctx, "format.json"); err != nil || !strings.Contains(string(data), `"version":1`) {
		t.Fatalf("expected retry recovery after 503, got (%q, %v)", string(data), err)
	}

	badBucket, err := isync.NewS3Store(ctx, config.S3Config{
		Bucket:          "nonexistent-bucket",
		Region:          "auto",
		Endpoint:        srv.URL,
		AccessKeyID:     "AK_TEST",
		SecretAccessKey: "SK_TEST",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badBucket.Get(ctx, "format.json"); err == nil || errors.Is(err, isync.ErrNotFound) || !strings.Contains(err.Error(), "NoSuchBucket") {
		t.Fatalf("expected NoSuchBucket error (not ErrNotFound), got %v", err)
	}

	mock.mu.Lock()
	mock.wrongRegion = "eu-west-1"
	mock.mu.Unlock()
	if _, err := st.List(ctx, ""); err == nil || !strings.Contains(err.Error(), `sync.s3.region = "eu-west-1"`) {
		t.Fatalf("expected region hint in error, got %v", err)
	}
}

func TestS3StoreVirtualHostedAndEndpointBasePath(t *testing.T) {
	ctx := context.Background()

	t.Run("endpoint with base path prefix", func(t *testing.T) {
		mock := newMockS3Server("my-bucket", "us-east-1", "AK", "SK")
		mock.basePath = "/s3-gateway"
		srv := httptest.NewServer(mock)
		defer srv.Close()

		st, err := isync.NewS3Store(ctx, config.S3Config{
			Bucket:          "my-bucket",
			Region:          "us-east-1",
			Endpoint:        srv.URL + "/s3-gateway",
			AccessKeyID:     "AK",
			SecretAccessKey: "SK",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Put(ctx, "format.json", []byte(`{"version":1}`+"\n")); err != nil {
			t.Fatalf("Put via base-path endpoint: %v", err)
		}
		got, err := st.Get(ctx, "format.json")
		if err != nil || !strings.Contains(string(got), `"version":1`) {
			t.Fatalf("Get via base-path endpoint: (%q, %v)", string(got), err)
		}
	})

	t.Run("virtual-hosted style when force_path_style = false", func(t *testing.T) {
		mock := newMockS3Server("vh-bucket", "us-east-1", "AK", "SK")
		mock.virtualHost = true
		srv := httptest.NewServer(mock)
		defer srv.Close()

		client := &http.Client{
			Transport: s3RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Host != "vh-bucket.s3.test" {
					return nil, fmt.Errorf("expected virtual-hosted Host vh-bucket.s3.test, got %q", req.Host)
				}
				cloned := req.Clone(req.Context())
				target, _ := http.NewRequestWithContext(req.Context(), req.Method, srv.URL+req.URL.RequestURI(), req.Body)
				target.Header = cloned.Header
				target.Host = req.Host
				target.ContentLength = req.ContentLength
				return http.DefaultTransport.RoundTrip(target)
			}),
		}

		f := false
		st, err := isync.NewS3Store(ctx, config.S3Config{
			Bucket:          "vh-bucket",
			Region:          "us-east-1",
			Endpoint:        "https://s3.test",
			ForcePathStyle:  &f,
			AccessKeyID:     "AK",
			SecretAccessKey: "SK",
		}, isync.WithS3HTTPClient(client))
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Put(ctx, "format.json", []byte(`{"version":1}`+"\n")); err != nil {
			t.Fatalf("Put virtual-hosted: %v", err)
		}
		objs, err := st.List(ctx, "")
		if err != nil || len(objs) != 1 || objs[0].Key != "format.json" {
			t.Fatalf("List virtual-hosted: objs=%+v err=%v", objs, err)
		}
	})
}

type s3RoundTripFunc func(*http.Request) (*http.Response, error)

func (f s3RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestS3SyncEngineAndAgeEncryptionEndToEnd(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	mock := newMockS3Server("isess-sync", "auto", "AK_E2E", "SK_E2E")
	srv := httptest.NewServer(mock)
	defer srv.Close()

	s3Cfg := config.S3Config{
		Bucket:          "isess-sync",
		Prefix:          "team-a",
		Region:          "auto",
		Endpoint:        srv.URL,
		AccessKeyID:     "AK_E2E",
		SecretAccessKey: "SK_E2E",
	}

	rawA, err := isync.NewS3Store(ctx, s3Cfg)
	if err != nil {
		t.Fatal(err)
	}
	rawB, err := isync.NewS3Store(ctx, s3Cfg)
	if err != nil {
		t.Fatal(err)
	}

	id1, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	ks := &isync.KeySet{
		Identities: []age.Identity{id1},
		Recipients: []age.Recipient{id1.Recipient()},
	}

	encA, err := isync.NewAgeStore(rawA, ks)
	if err != nil {
		t.Fatal(err)
	}
	encB, err := isync.NewAgeStore(rawB, ks)
	if err != nil {
		t.Fatal(err)
	}

	stA, err := store.Open(filepath.Join(tmp, "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer stA.Close()
	stB, err := store.Open(filepath.Join(tmp, "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer stB.Close()

	engA, err := isync.NewEngine(stA, encA, isync.EngineConfig{
		MachineID:        "mach-a",
		CompactThreshold: 2,
		Encryption:       "age",
	})
	if err != nil {
		t.Fatal(err)
	}
	engB, err := isync.NewEngine(stB, encB, isync.EngineConfig{
		MachineID:        "mach-b",
		CompactThreshold: 2,
		Encryption:       "age",
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC).UnixMilli()
	seed := func(st *store.Store, mid, sid, content string, ts int64) {
		b := &model.SessionBundle{
			V:         model.BundleVersion,
			Op:        model.OpUpsert,
			SessionID: sid,
			Session: &model.Session{
				ID:           sid,
				Agent:        "claude_code",
				NativeID:     strings.TrimPrefix(sid, "claude_code:"),
				MachineID:    mid,
				MachineName:  mid,
				Title:        "S3 session " + sid,
				StartedAt:    ts - 1000,
				UpdatedAt:    ts,
				MessageCount: 1,
			},
			Messages: []model.Message{{Seq: 1, Role: "user", Content: content, Timestamp: ts}},
		}
		b.Session.ContentHash = model.ComputeHash(b)
		if _, err := st.UpsertSession(ctx, b, true, false); err != nil {
			t.Fatal(err)
		}
	}

	seed(stA, "mach-a", "claude_code:s1", "hello from s3 cloudflare r2", now)
	rep1, err := engA.Push(ctx)
	if err != nil || rep1.SessionsPushed != 1 {
		t.Fatalf("push 1: rep=%+v err=%v", rep1, err)
	}

	seed(stA, "mach-a", "claude_code:s2", "second session triggers compaction", now+5000)
	rep2, err := engA.Push(ctx)
	if err != nil || rep2.SessionsPushed != 1 || !rep2.Compacted {
		t.Fatalf("push 2 (compaction): rep=%+v err=%v", rep2, err)
	}

	insp, err := isync.InspectStore(ctx, rawA)
	if err != nil {
		t.Fatal(err)
	}
	if !insp.HasFormat || insp.Format.Encryption != "age" || len(insp.PlaintextKeys) != 0 || len(insp.EncryptedKeys) != 1 {
		t.Fatalf("unexpected S3 store encryption state after compaction: %+v", insp)
	}

	pullB, err := engB.Pull(ctx)
	if err != nil {
		t.Fatalf("pull B: %v", err)
	}
	if pullB.SessionsUpdated != 2 || len(pullB.Errors) != 0 {
		t.Fatalf("unexpected pull B report: %+v", pullB)
	}

	hits, err := stB.Search(ctx, store.SearchQuery{Query: "cloudflare"})
	if err != nil || len(hits) != 1 || hits[0].Session.ID != "claude_code:s1" {
		t.Fatalf("expected B to search synced S3 session, got hits=%+v err=%v", hits, err)
	}
}
