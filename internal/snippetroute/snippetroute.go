/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

// Package snippetroute maps a --snippet value to the request path that serves
// it, so flag validation and request handling agree on that path.
package snippetroute

import (
	"path"
	"path/filepath"
	"strings"
)

// Name returns the path below the Jsonnet endpoint at which a --snippet value
// is served: slash-separated, cleaned, and without a leading slash. This is the
// name net/http.ServeMux hands the handler for a plain URL, since it cleans the
// request path before routing. A result of "", "." or ".." names no file.
//
// Apply it to configured values only. Cleaning a request's name would resolve
// escaped ".." segments that ServeMux passes through.
func Name(value string) string {
	return strings.TrimPrefix(path.Clean(filepath.ToSlash(value)), "/")
}
