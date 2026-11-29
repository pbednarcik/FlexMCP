package transport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"
)

// The hold of a cut answer's reader (holdCutReader) keeps the cut connection
// out of net/http's pool by three facts of its HTTP/1 transport that are not
// its API: the reader runs GotFirstResponseByte before it pools the
// connection of a response with no body; a cancelled round trip returns
// without waiting for that reader; and the pool refuses the connection the
// cancel closed. The hold's own pins drive a RoundTripper of their own, so
// only this test sees a Go release move one. Red here, a cut can again fail
// a caller's request with its cause, or each cut answer costs its reader the
// whole hold; red at "never offered it to the pool", net/http may hand a
// response with no body over before it pools the connection, the defect's
// own fix (golang/go#82547; on tip for Go 1.28). Do not loosen it: read that
// release's persistConn readLoop and roundTrip before moving the hold, and
// hold the reader where the pool is decided now, or post the answers on a
// transport of their own.
func TestStreamableHTTP_NetHTTPKeepsACutConnectionOutOfItsPool(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	client := &http.Client{Transport: &http.Transport{}}
	t.Cleanup(client.CloseIdleConnections)
	// post posts on ctx with trace and sends on conn the local address of
	// the connection it goes on, as GotConn reports it before the write.
	post := func(ctx context.Context, trace *httptrace.ClientTrace, conn chan<- string) error {
		trace.GotConn = func(info httptrace.GotConnInfo) { conn <- info.Conn.LocalAddr().String() }
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodPost, server.URL, strings.NewReader("{}"))
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}
	connOf := func(conn <-chan string) string {
		select {
		case c := <-conn:
			return c
		default:
			return "none"
		}
	}

	inHook, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	putIdle := make(chan error, 1)
	cutConn := make(chan string, 1)
	cut, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cutDone := make(chan error, 1)
	go func() {
		cutDone <- post(cut, &httptrace.ClientTrace{
			GotFirstResponseByte: func() { close(inHook); <-release },
			PutIdleConn:          func(err error) { putIdle <- err },
		}, cutConn)
	}()
	select {
	case <-inHook:
	case <-time.After(readerHeldTimeout):
		t.Fatal("the POST's response never began")
	}
	held := connOf(cutConn)

	// While its reader is in GotFirstResponseByte, the connection is not idle.
	otherConn := make(chan string, 1)
	bounded, stop := context.WithTimeout(t.Context(), readerHeldTimeout)
	err := post(bounded, &httptrace.ClientTrace{}, otherConn)
	stop()
	if other := connOf(otherConn); other == held {
		t.Fatalf("a request made while a response's first byte was traced went on that response's connection %s (%v): net/http pools it before the trace", held, err)
	}
	if err != nil {
		t.Fatalf("a request made while a response's first byte was traced failed: %v", err)
	}

	cause := errors.New("cut")
	cancel(cause)
	select {
	case err := <-cutDone:
		if !errors.Is(err, cause) {
			t.Fatalf("the cut round trip returned %v; want the cut's cause", err)
		}
	case <-time.After(readerHeldTimeout):
		t.Fatal("the cut round trip waited for its reader, held in GotFirstResponseByte")
	}
	close(release)
	select {
	case err := <-putIdle:
		if err == nil {
			t.Fatal("the reader pooled the connection its round trip's cut closed")
		}
	case <-time.After(readerHeldTimeout):
		t.Fatal("the reader of the cut connection never offered it to the pool")
	}
	nextConn := make(chan string, 1)
	if err := post(t.Context(), &httptrace.ClientTrace{}, nextConn); err != nil {
		t.Fatalf("the request after the cut failed: %v", err)
	}
	if next := connOf(nextConn); next == held {
		t.Fatalf("the request after the cut went on the cut connection %s", held)
	}
}
