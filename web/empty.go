//go:build !web

// Package web supplies the API's static handler. Development runs Vite
// separately and does not require JavaScript tooling to build the Go roles.
package web

import "net/http"

func Handler() http.Handler { return http.NotFoundHandler() }
