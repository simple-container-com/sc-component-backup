// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package scheduler

import "testing"

func TestSpecFromConnection_CloudSQL(t *testing.T) {
	s := specFromConnection(map[string]string{"driver": "postgres", "instance": "p:r:i", "ip_type": "PRIVATE", "user": "u"})
	if s.CloudSQLInstance != "p:r:i" || !s.CloudSQLPrivateIP || s.User != "u" {
		t.Fatalf("got %+v", s)
	}
	s = specFromConnection(map[string]string{"driver": "postgres", "host": "h"})
	if s.CloudSQLInstance != "" || s.CloudSQLPrivateIP {
		t.Fatalf("plain conn gained cloud sql fields: %+v", s)
	}
}
