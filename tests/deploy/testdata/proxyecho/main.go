// Command proxyecho is the backend of tests/deploy/proxy_docker_test.go: it stands for the API (:8080) behind the
// real TLS proxy and tells the test what reached it. Every answer is a JSON "seen" record (the marker, the port, the
// path, the headers, the body's byte count, the TCP peer). A test-only program: it is never part of the product.
package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"time"
)

// Marker is in every answer of this backend: an answer without it did not come from here.
const Marker = "proxyecho-backend"

type seen struct {
	Marker  string              `json:"marker"`
	Port    string              `json:"port"`
	Method  string              `json:"method"`
	Path    string              `json:"path"`
	RawURI  string              `json:"raw_uri"`
	Host    string              `json:"host"`
	Headers map[string][]string `json:"headers"`
	Bytes   int64               `json:"bytes"`
	BodyErr string              `json:"body_err,omitempty"`
	Peer    string              `json:"peer"`
}

// routes are the paths a module's file of this program serves itself (ws.go: the WebSocket echo); every other path
// gets the "seen" record.
var routes = map[string]http.Handler{}

func main() {
	seenHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := seen{Marker: Marker, Port: "8080", Method: r.Method, Path: r.URL.Path, RawURI: r.RequestURI, Host: r.Host,
			Headers: r.Header, Peer: r.RemoteAddr}
		n, err := io.Copy(io.Discard, r.Body)
		s.Bytes = n
		if err != nil {
			s.BodyErr = err.Error()
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(s); err != nil {
			log.Printf("proxyecho: %v", err)
		}
	})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if route, ok := routes[r.URL.Path]; ok {
			route.ServeHTTP(w, r)
			return
		}
		seenHandler.ServeHTTP(w, r)
	})
	srv := &http.Server{Addr: ":8080", Handler: h, ReadHeaderTimeout: time.Minute}
	log.Fatal(srv.ListenAndServe())
}
