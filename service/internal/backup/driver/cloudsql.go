// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"regexp"
	"sync"

	"cloud.google.com/go/cloudsqlconn"
)

// CloudSQLDialer opens an authenticated, TLS-wrapped connection to a
// Cloud SQL instance ("project:region:instance").
type CloudSQLDialer interface {
	Dial(ctx context.Context, instance string, privateIP bool) (net.Conn, error)
}

// cloudSQLDialerFactory is swapped by tests; production uses the Cloud
// SQL Go connector with Application Default Credentials (the Cloud Run
// service account, which needs roles/cloudsql.client).
var cloudSQLDialerFactory = defaultCloudSQLDialer

type closableDialer interface {
	CloudSQLDialer
	Close() error
}

// newConnector is swapped by tests. A failed init is not cached, so a
// cold-start metadata hiccup does not disable Cloud SQL backups until the
// container is replaced.
var newConnector = func(ctx context.Context) (closableDialer, error) {
	d, err := cloudsqlconn.NewDialer(context.WithoutCancel(ctx))
	if err != nil {
		return nil, err
	}
	return connectorDialer{d: d}, nil
}

var (
	connectorMu sync.Mutex
	connector   closableDialer
)

type connectorDialer struct{ d *cloudsqlconn.Dialer }

func (c connectorDialer) Close() error { return c.d.Close() }

func (c connectorDialer) Dial(ctx context.Context, instance string, privateIP bool) (net.Conn, error) {
	var opts []cloudsqlconn.DialOption
	if privateIP {
		opts = append(opts, cloudsqlconn.WithPrivateIP())
	}
	return c.d.Dial(ctx, instance, opts...)
}

func defaultCloudSQLDialer(ctx context.Context) (CloudSQLDialer, error) {
	connectorMu.Lock()
	defer connectorMu.Unlock()
	if connector == nil {
		d, err := newConnector(ctx)
		if err != nil {
			return nil, fmt.Errorf("cloud sql connector (ADC): %w", err)
		}
		connector = d
	}
	return connector, nil
}

// CloseCloudSQLDialer stops the shared connector's background refresh.
func CloseCloudSQLDialer() error {
	connectorMu.Lock()
	defer connectorMu.Unlock()
	if connector == nil {
		return nil
	}
	err := connector.Close()
	connector = nil
	return err
}

var cloudSQLInstanceRe = regexp.MustCompile(`^[a-z0-9.:-]+:[a-z0-9-]+:[a-z0-9-]+$`)

// ValidCloudSQLInstance reports a "project:region:instance" connection
// name (the project part may carry a "domain:" prefix).
func ValidCloudSQLInstance(s string) bool {
	return cloudSQLInstanceRe.MatchString(s)
}

// cloudSQLTunnel is a loopback listener that forwards each accepted
// connection through the Cloud SQL connector. pg_dump / pg_restore / psql
// speak plain TCP to it; TLS and IAM auth happen in the connector, which
// is why the libpq leg runs with sslmode=disable.
type cloudSQLTunnel struct {
	ln   net.Listener
	wg   sync.WaitGroup
	port int
}

func openCloudSQLTunnel(ctx context.Context, instance string, privateIP bool) (*cloudSQLTunnel, error) {
	if !ValidCloudSQLInstance(instance) {
		return nil, fmt.Errorf("cloud sql instance %q is not a project:region:instance connection name", instance)
	}
	dialer, err := cloudSQLDialerFactory(ctx)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("cloud sql tunnel listen: %w", err)
	}
	t := &cloudSQLTunnel{ln: ln, port: ln.Addr().(*net.TCPAddr).Port}
	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			t.wg.Add(1)
			go func() {
				defer t.wg.Done()
				defer client.Close()
				upstream, err := dialer.Dial(ctx, instance, privateIP)
				if err != nil {
					// libpq only reports "server closed the connection"; the
					// IAM or network cause is here.
					slog.WarnContext(ctx, "cloud sql dial failed", "instance", instance, "privateIp", privateIP, "err", err)
					return
				}
				defer upstream.Close()
				pipe(client, upstream)
			}()
		}
	}()
	return t, nil
}

func pipe(a, b net.Conn) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		} else {
			_ = dst.Close()
		}
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	<-done
}

func (t *cloudSQLTunnel) Close() error {
	err := t.ln.Close()
	t.wg.Wait()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// withCloudSQL rewrites conn to go through a loopback tunnel when it names
// a Cloud SQL instance, and returns the closer. A conn without an
// instance is returned unchanged with a no-op closer.
func withCloudSQL(ctx context.Context, conn ConnectionSpec) (ConnectionSpec, func(), error) {
	if conn.CloudSQLInstance == "" {
		return conn, func() {}, nil
	}
	t, err := openCloudSQLTunnel(ctx, conn.CloudSQLInstance, conn.CloudSQLPrivateIP)
	if err != nil {
		return conn, nil, err
	}
	if conn.URI != "" {
		_, _, user, db, _ := parsePgURI(conn.URI)
		if conn.User == "" {
			conn.User = user
		}
		if conn.Database == "" {
			conn.Database = db
		}
		conn.URI = ""
	}
	conn.Host = "127.0.0.1"
	conn.Port = t.port
	conn.SSLMode = "disable"
	conn.CloudSQLInstance = ""
	return conn, func() { _ = t.Close() }, nil
}
