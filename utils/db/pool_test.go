package db_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/dfryer1193/mjolnir/utils/db"
)

// TestConnectReloadsRotatedClientCertificate checks that a pool built by
// Connect presents the client certificate currently on disk to each new
// connection, so a certificate renewed in place (as the kubelet updates a
// mounted Secret, by swapping a symlink) is used without a restart.
func TestConnectReloadsRotatedClientCertificate(t *testing.T) {
	ca := newCA(t)
	dir := t.TempDir()
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.der})
	if err := os.WriteFile(filepath.Join(dir, "ca.crt"), caPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	// Kubelet layout: tls.crt -> ..data/tls.crt, ..data -> a versioned directory.
	mountClientCert(t, dir, "v1", ca.issue(t, "first", false))
	for _, name := range []string{"tls.crt", "tls.key"} {
		if err := os.Symlink(filepath.Join("..data", name), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}

	seen := make(chan string, 16)
	addr := fakePostgres(t, ca, seen)

	q := url.Values{}
	q.Set("sslmode", "verify-full")
	q.Set("sslrootcert", filepath.Join(dir, "ca.crt"))
	q.Set("sslcert", filepath.Join(dir, "tls.crt"))
	q.Set("sslkey", filepath.Join(dir, "tls.key"))
	dsn := (&url.URL{Scheme: "postgres", User: url.User("app"), Host: addr, Path: "/app", RawQuery: q.Encode()}).String()

	pool, err := db.Connect(t.Context(), dsn, db.Config{MinConns: 0, MaxConns: 1, ConnTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if got := <-seen; got != "first" {
		t.Fatalf("first connection presented %q, want %q", got, "first")
	}

	mountClientCert(t, dir, "v2", ca.issue(t, "second", false))
	pool.Raw().Reset() // drop the open connection so the next Ping dials again
	if err = pool.Raw().Ping(t.Context()); err != nil {
		t.Fatalf("Ping after rotation: %v", err)
	}
	if got := <-seen; got != "second" {
		t.Errorf("connection after rotation presented %q, want %q", got, "second")
	}
}

// mountClientCert writes a key pair into dir/<version> and points dir/..data
// at it, replacing the previous version atomically.
func mountClientCert(t *testing.T, dir, version string, pair keyPair) {
	t.Helper()
	vdir := filepath.Join(dir, version)
	if err := os.Mkdir(vdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vdir, "tls.crt"), pair.certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vdir, "tls.key"), pair.keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(dir, "..data_tmp")
	if err := os.Symlink(version, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}
}

// fakePostgres accepts TLS connections that must present a client
// certificate signed by ca, sends the certificate's CommonName to seen, and
// answers the startup and simple queries just enough for Connect and Ping.
func fakePostgres(t *testing.T, ca testCA, seen chan<- string) string {
	t.Helper()
	server := ca.issue(t, "localhost", true)
	cert, err := tls.X509KeyPair(server.certPEM, server.keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	tlsConfig := &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		MinVersion:   tls.VersionTLS12,
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go serve(conn, tlsConfig, seen)
		}
	}()

	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return net.JoinHostPort("localhost", port)
}

func serve(raw net.Conn, tlsConfig *tls.Config, seen chan<- string) {
	defer func() { _ = raw.Close() }()

	startup, err := pgproto3.NewBackend(raw, raw).ReceiveStartupMessage()
	if err != nil {
		return
	}
	if _, ok := startup.(*pgproto3.SSLRequest); !ok {
		return
	}
	if _, err = raw.Write([]byte{'S'}); err != nil {
		return
	}
	conn := tls.Server(raw, tlsConfig)
	if err = conn.Handshake(); err != nil {
		return
	}
	seen <- conn.ConnectionState().PeerCertificates[0].Subject.CommonName

	be := pgproto3.NewBackend(conn, conn)
	if _, err = be.ReceiveStartupMessage(); err != nil {
		return
	}
	be.Send(&pgproto3.AuthenticationOk{})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if be.Flush() != nil {
		return
	}
	for {
		msg, receiveErr := be.Receive()
		if receiveErr != nil {
			return
		}
		switch msg.(type) {
		case *pgproto3.Query:
			be.Send(&pgproto3.EmptyQueryResponse{})
			be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			if be.Flush() != nil {
				return
			}
		case *pgproto3.Terminate:
			return
		}
	}
}

type keyPair struct {
	certPEM, keyPEM []byte
}

type testCA struct {
	cert *x509.Certificate
	der  []byte
	key  *ecdsa.PrivateKey
}

func newCA(t *testing.T) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return testCA{cert: cert, der: der, key: key}
}

func (ca testCA) issue(t *testing.T, commonName string, server bool) keyPair {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	if server {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		tmpl.DNSNames = []string{commonName}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return keyPair{
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
	}
}
