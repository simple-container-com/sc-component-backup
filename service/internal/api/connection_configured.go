// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

// connectionConfigured reports whether a tenant resource carries a usable
// credential: a URI, or (Cloud SQL / host form) an address plus a password.
func connectionConfigured(c map[string]string) bool {
	if c["uri"] != "" {
		return true
	}
	return (c["instance"] != "" || c["host"] != "") && c["password"] != ""
}
