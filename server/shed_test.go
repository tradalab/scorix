package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAHandlerHeldByShedTakesAPlaceOfTheInFlightCap(t *testing.T) {
	s := New(Options{MaxInFlight: 1})
	entered, release := make(chan struct{}), make(chan struct{})
	slow := s.Shed(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(entered)
		<-release
	}))
	done := make(chan struct{})
	go func() {
		slow.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/a", nil))
		close(done)
	}()
	<-entered
	ran := false
	w := httptest.NewRecorder()
	s.Shed(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { ran = true })).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/b", nil))
	close(release)
	<-done
	if w.Code != http.StatusServiceUnavailable || ran {
		t.Fatalf("a call over the cap = %d, ran %v", w.Code, ran)
	}
}
