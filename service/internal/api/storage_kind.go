// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import "strings"

// StorageKind names the archive backend from its location string.
func StorageKind(location string) string {
	switch {
	case strings.HasPrefix(location, "gs://"):
		return "gcs"
	case strings.HasPrefix(location, "s3://"), location == "":
		return "s3"
	default:
		return "filesystem"
	}
}
