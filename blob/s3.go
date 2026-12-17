package blob

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// The one real driver: S3 over its REST API, signed by hand.
//
// The module's dependency set is deliberately small and the AWS SDK would be its largest member
// by an order of magnitude, pulled in for four verbs and a signature. SigV4 is a documented,
// stable algorithm with published test vectors, which are pinned in s3_test.go; the driver is
// exercised for real by an opt-in test against a live bucket (CLOBBER_TEST_S3_BUCKET) and by
// the restore drill. Anything cleverer than sign-request-parse-response belongs to the caller.

// S3 talks to one bucket in one region.
type S3 struct {
	bucket   string
	region   string
	endpoint string // empty means AWS, virtual-hosted style; set means path-style (tests, minio)
	sse      bool
	client   *http.Client
	creds    credentialSource
}

// S3Option configures the driver.
type S3Option func(*S3)

// WithEndpoint points the driver at a non-AWS endpoint (path-style addressing). Tests use it.
func WithEndpoint(endpoint string) S3Option { return func(s *S3) { s.endpoint = endpoint } }

// WithoutSSE turns off the x-amz-server-side-encryption header, for endpoints that refuse it.
func WithoutSSE() S3Option { return func(s *S3) { s.sse = false } }

// WithStaticCredentials pins credentials, for tests.
func WithStaticCredentials(key, secret, session string) S3Option {
	return func(s *S3) {
		s.creds = &staticCredentials{credentials{key: key, secret: secret, session: session}}
	}
}

// NewS3 returns a driver for one bucket. Credentials resolve per request from the environment,
// the shared credentials file, or the instance metadata service, in that order, cached until
// they expire; which is the same chain every AWS tool walks, minus the parts nothing here uses.
// Peer names the endpoint this driver talks to, for the tracing decorator in trace.go. It is
// the same host the request builder composes, kept in one place so the two cannot drift.
func (s *S3) Peer() (host, bucket string) {
	if s.endpoint != "" {
		return s.endpoint, s.bucket
	}
	return s.bucket + ".s3." + s.region + ".amazonaws.com", s.bucket
}

func NewS3(bucket, region string, opts ...S3Option) *S3 {
	s := &S3{
		bucket: bucket,
		region: region,
		sse:    true,
		client: &http.Client{Timeout: 60 * time.Second},
		creds:  &chainCredentials{},
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

func (s *S3) Put(ctx context.Context, key string, data []byte) error {
	headers := map[string]string{}
	if s.sse {
		headers["x-amz-server-side-encryption"] = "AES256"
	}
	resp, err := s.do(ctx, http.MethodPut, key, nil, headers, data)
	if err != nil {
		return err
	}
	defer drain(resp)
	return s.statusErr(resp, key)
}

func (s *S3) Get(ctx context.Context, key string) ([]byte, error) {
	resp, err := s.do(ctx, http.MethodGet, key, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		io.Copy(io.Discard, resp.Body)
		return nil, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, s.bodyErr(resp, key)
	}
	return io.ReadAll(resp.Body)
}

// GetRange asks for bytes=off-(off+n-1). S3 answers 206 with the window, 416 when off is past
// the end (which the interface reads as an empty window, not an error), 404 when the key is
// not there.
func (s *S3) GetRange(ctx context.Context, key string, off, n int64) ([]byte, error) {
	if n <= 0 {
		return []byte{}, nil
	}
	headers := map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", off, off+n-1)}
	resp, err := s.do(ctx, http.MethodGet, key, nil, headers, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotFound:
		io.Copy(io.Discard, resp.Body)
		return nil, ErrNotFound
	case http.StatusRequestedRangeNotSatisfiable:
		io.Copy(io.Discard, resp.Body)
		return []byte{}, nil
	case http.StatusOK, http.StatusPartialContent:
		// 200 means the server ignored the range (a proxy, a fake); the window is cut here
		// so the caller sees the same bytes either way.
		data, err := io.ReadAll(io.LimitReader(resp.Body, off+n))
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusOK {
			if off >= int64(len(data)) {
				return []byte{}, nil
			}
			data = data[off:]
		}
		return data, nil
	}
	return nil, s.bodyErr(resp, key)
}

func (s *S3) Delete(ctx context.Context, key string) error {
	resp, err := s.do(ctx, http.MethodDelete, key, nil, nil, nil)
	if err != nil {
		return err
	}
	defer drain(resp)
	// S3 answers 204 for deletes, present or not, which matches the interface's reading.
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return s.statusErr(resp, key)
}

func (s *S3) PutIfAbsent(ctx context.Context, key string, data []byte) (string, error) {
	headers := map[string]string{"If-None-Match": "*"}
	if s.sse {
		headers["x-amz-server-side-encryption"] = "AES256"
	}
	resp, err := s.do(ctx, http.MethodPut, key, nil, headers, data)
	if err != nil {
		return "", err
	}
	defer drain(resp)
	if resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusConflict {
		return "", ErrPrecondition
	}
	if err := s.statusErr(resp, key); err != nil {
		return "", err
	}
	return resp.Header.Get("ETag"), nil
}

func (s *S3) PutIfMatch(ctx context.Context, key string, data []byte, etag string) (string, error) {
	headers := map[string]string{"If-Match": etag}
	if s.sse {
		headers["x-amz-server-side-encryption"] = "AES256"
	}
	resp, err := s.do(ctx, http.MethodPut, key, nil, headers, data)
	if err != nil {
		return "", err
	}
	defer drain(resp)
	switch resp.StatusCode {
	case http.StatusPreconditionFailed, http.StatusConflict:
		return "", ErrPrecondition
	case http.StatusNotFound:
		return "", ErrNotFound
	}
	if err := s.statusErr(resp, key); err != nil {
		return "", err
	}
	return resp.Header.Get("ETag"), nil
}

func (s *S3) List(ctx context.Context, prefix string) ([]Object, error) {
	var out []Object
	token := ""
	for {
		q := url.Values{}
		q.Set("list-type", "2")
		q.Set("prefix", prefix)
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := s.do(ctx, http.MethodGet, "", q, nil, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			err := s.bodyErr(resp, prefix)
			resp.Body.Close()
			return nil, err
		}
		var page struct {
			IsTruncated           bool   `xml:"IsTruncated"`
			NextContinuationToken string `xml:"NextContinuationToken"`
			Contents              []struct {
				Key  string `xml:"Key"`
				Size int64  `xml:"Size"`
				ETag string `xml:"ETag"`
			} `xml:"Contents"`
		}
		derr := xml.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if derr != nil {
			return nil, fmt.Errorf("blob: listing %s: %w", prefix, derr)
		}
		for _, c := range page.Contents {
			out = append(out, Object{Key: c.Key, Size: c.Size, ETag: c.ETag})
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			return out, nil
		}
		token = page.NextContinuationToken
	}
}

func (s *S3) SetRetention(ctx context.Context, key string, until time.Time) error {
	body := []byte(`<Retention><Mode>GOVERNANCE</Mode><RetainUntilDate>` +
		until.UTC().Format(time.RFC3339) + `</RetainUntilDate></Retention>`)
	sum := md5.Sum(body)
	headers := map[string]string{"Content-MD5": base64.StdEncoding.EncodeToString(sum[:])}
	q := url.Values{}
	q.Set("retention", "")
	resp, err := s.do(ctx, http.MethodPut, key, q, headers, body)
	if err != nil {
		return err
	}
	defer drain(resp)
	return s.statusErr(resp, key)
}

func (s *S3) statusErr(resp *http.Response, key string) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return s.bodyErr(resp, key)
}

func (s *S3) bodyErr(resp *http.Response, key string) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	return fmt.Errorf("blob: s3 %s on %s/%s: %s", resp.Status, s.bucket, key, strings.TrimSpace(string(body)))
}

func drain(resp *http.Response) {
	io.Copy(io.Discard, io.LimitReader(resp.Body, 8192))
	resp.Body.Close()
}

// do signs and sends one request. Query and headers may be nil.
func (s *S3) do(ctx context.Context, method, key string, query url.Values, headers map[string]string, body []byte) (*http.Response, error) {
	creds, err := s.creds.get(ctx, s.client)
	if err != nil {
		return nil, err
	}

	host := s.bucket + ".s3." + s.region + ".amazonaws.com"
	path := "/" + uriEncode(key, true)
	scheme := "https"
	if s.endpoint != "" {
		u, err := url.Parse(s.endpoint)
		if err != nil {
			return nil, fmt.Errorf("blob: endpoint %q: %w", s.endpoint, err)
		}
		host = u.Host
		scheme = u.Scheme
		path = "/" + uriEncode(s.bucket, true) + path
		if path[len(path)-1] == '/' && key == "" {
			path = path[:len(path)-1]
		}
	}
	if key == "" && s.endpoint == "" {
		path = "/"
	}

	if headers == nil {
		headers = map[string]string{}
	}
	now := time.Now().UTC()
	payloadHash := sha256.Sum256(body)
	headers["host"] = host
	headers["x-amz-date"] = now.Format("20060102T150405Z")
	headers["x-amz-content-sha256"] = hex.EncodeToString(payloadHash[:])
	if creds.session != "" {
		headers["x-amz-security-token"] = creds.session
	}
	auth := signV4(method, path, query, headers, hex.EncodeToString(payloadHash[:]),
		now, s.region, "s3", creds.key, creds.secret)

	rawQuery := canonicalQuery(query)
	u := scheme + "://" + host + path
	if rawQuery != "" {
		u += "?" + rawQuery
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		if k == "host" {
			continue
		}
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", auth)
	return s.client.Do(req)
}

// signV4 computes the Authorization header for one request, per the published algorithm. It is
// a pure function of its arguments so the documented test vectors can pin it.
func signV4(method, path string, query url.Values, headers map[string]string,
	payloadHash string, now time.Time, region, service, accessKey, secret string,
) string {
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, strings.ToLower(k))
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, k := range names {
		canonHeaders.WriteString(k)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(strings.TrimSpace(headerValue(headers, k)))
		canonHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(names, ";")

	canonical := method + "\n" +
		path + "\n" +
		canonicalQuery(query) + "\n" +
		canonHeaders.String() + "\n" +
		signedHeaders + "\n" +
		payloadHash

	scope := now.Format("20060102") + "/" + region + "/" + service + "/aws4_request"
	canonicalSum := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" +
		now.Format("20060102T150405Z") + "\n" +
		scope + "\n" +
		hex.EncodeToString(canonicalSum[:])

	kDate := hmacSHA256([]byte("AWS4"+secret), now.Format("20060102"))
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, toSign))

	return "AWS4-HMAC-SHA256 Credential=" + accessKey + "/" + scope +
		", SignedHeaders=" + signedHeaders + ", Signature=" + signature
}

func headerValue(headers map[string]string, lower string) string {
	for k, v := range headers {
		if strings.ToLower(k) == lower {
			return v
		}
	}
	return ""
}

func hmacSHA256(key []byte, msg string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(msg))
	return h.Sum(nil)
}

// canonicalQuery renders query parameters the way the signature wants them: sorted, strictly
// URI encoded, empty values kept as key=.
func canonicalQuery(query url.Values) string {
	if len(query) == 0 {
		return ""
	}
	keys := make([]string, 0, len(query))
	for k := range query {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		vs := append([]string(nil), query[k]...)
		sort.Strings(vs)
		for j, v := range vs {
			if i > 0 || j > 0 {
				b.WriteByte('&')
			}
			b.WriteString(uriEncode(k, false))
			b.WriteByte('=')
			b.WriteString(uriEncode(v, false))
		}
	}
	return b.String()
}

// uriEncode is the signature's own encoding: unreserved characters bare, everything else
// percent encoded uppercase, and the path variant keeps its slashes.
func uriEncode(s string, keepSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9',
			c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && keepSlash:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// Credentials.

type credentials struct {
	key, secret, session string
	expiry               time.Time
}

type credentialSource interface {
	get(ctx context.Context, client *http.Client) (credentials, error)
}

type staticCredentials struct{ c credentials }

func (s *staticCredentials) get(context.Context, *http.Client) (credentials, error) {
	return s.c, nil
}

// chainCredentials walks environment, shared file, instance metadata; caches until expiry.
type chainCredentials struct {
	mu     sync.Mutex
	cached credentials
}

func (c *chainCredentials) get(ctx context.Context, client *http.Client) (credentials, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cached.key != "" && (c.cached.expiry.IsZero() || time.Until(c.cached.expiry) > 5*time.Minute) {
		return c.cached, nil
	}
	if k, s := os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY"); k != "" && s != "" {
		c.cached = credentials{key: k, secret: s, session: os.Getenv("AWS_SESSION_TOKEN")}
		return c.cached, nil
	}
	if creds, ok := sharedFileCredentials(); ok {
		c.cached = creds
		return c.cached, nil
	}
	creds, err := imdsCredentials(ctx, client)
	if err != nil {
		return credentials{}, fmt.Errorf("blob: no AWS credentials in the environment, the shared file or IMDS: %w", err)
	}
	c.cached = creds
	return c.cached, nil
}

// sharedFileCredentials reads ~/.aws/credentials, default profile or AWS_PROFILE. A tiny INI
// walk, deliberately: two keys and an optional third are all anything here needs.
func sharedFileCredentials() (credentials, bool) {
	home, err := os.UserHomeDir()
	if err != nil {
		return credentials{}, false
	}
	data, err := os.ReadFile(filepath.Join(home, ".aws", "credentials"))
	if err != nil {
		return credentials{}, false
	}
	profile := os.Getenv("AWS_PROFILE")
	if profile == "" {
		profile = "default"
	}
	var in bool
	var creds credentials
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			in = strings.Trim(line, "[]") == profile
			continue
		}
		if !in || line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "aws_access_key_id":
			creds.key = strings.TrimSpace(v)
		case "aws_secret_access_key":
			creds.secret = strings.TrimSpace(v)
		case "aws_session_token":
			creds.session = strings.TrimSpace(v)
		}
	}
	return creds, creds.key != "" && creds.secret != ""
}

// imdsCredentials asks the instance metadata service (IMDSv2), which is how a cell on EC2 with
// an instance profile gets its keys. Short timeouts: off EC2 this address does not answer, and
// hanging a shipper on it would be worse than failing.
func imdsCredentials(ctx context.Context, client *http.Client) (credentials, error) {
	imds := &http.Client{Timeout: 2 * time.Second}
	tokenReq, err := http.NewRequestWithContext(ctx, http.MethodPut,
		"http://169.254.169.254/latest/api/token", nil)
	if err != nil {
		return credentials{}, err
	}
	tokenReq.Header.Set("X-aws-ec2-metadata-token-ttl-seconds", "21600")
	tokenResp, err := imds.Do(tokenReq)
	if err != nil {
		return credentials{}, err
	}
	token, _ := io.ReadAll(io.LimitReader(tokenResp.Body, 512))
	tokenResp.Body.Close()

	get := func(path string) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			"http://169.254.169.254/latest/meta-data/"+path, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-aws-ec2-metadata-token", string(token))
		resp, err := imds.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("imds %s: %s", path, resp.Status)
		}
		return io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	}

	role, err := get("iam/security-credentials/")
	if err != nil {
		return credentials{}, err
	}
	raw, err := get("iam/security-credentials/" + strings.TrimSpace(string(role)))
	if err != nil {
		return credentials{}, err
	}
	var doc struct {
		AccessKeyId     string
		SecretAccessKey string
		Token           string
		Expiration      time.Time
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return credentials{}, err
	}
	return credentials{
		key: doc.AccessKeyId, secret: doc.SecretAccessKey,
		session: doc.Token, expiry: doc.Expiration,
	}, nil
}
