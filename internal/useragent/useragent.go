// Package useragent holds the one string this product puts on requests that
// leave its machines.
//
// It exists because Go's default is "Go-http-client/2.0", and the request that
// matters most here is a webhook delivery: it lands in a customer's access log,
// next to every other bot on the internet, saying nothing about who it is. A
// receiver that wants to filter, rate limit or alert on our deliveries had
// nothing of ours to match on (CLO-264).
//
// One constant rather than a string per call site, so the answer to "what do we
// call ourselves out there" is in one file. The version is ours and not Go's:
// it moves when the shape of what we send changes, which is the only thing a
// receiver could act on.
package useragent

import "net/http"

const UserAgent = "Clobber-http-client/1.0"

// Set stamps the header on a request. A helper rather than a bare constant at
// every call site, because the header name is as easy to typo as the value and
// a misspelled one is invisible: the request still goes out, still says
// Go-http-client, and nothing fails.
func Set(req *http.Request) {
	req.Header.Set("User-Agent", UserAgent)
}
