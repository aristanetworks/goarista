// Copyright (c) 2026 Arista Networks, Inc.
// Use of this source code is governed by the Apache License 2.0
// that can be found in the COPYING file.

package gnmi

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"flag"
	"fmt"
	"math/big"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	pb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
)

func newTLSCertificate(t *testing.T) (tls.Certificate, []byte) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	return cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

type tlsTestServer struct {
	pb.UnimplementedGNMIServer
}

func (tlsTestServer) Capabilities(ctx context.Context,
	req *pb.CapabilityRequest) (*pb.CapabilityResponse, error) {
	return &pb.CapabilityResponse{}, nil
}

func startTLSTestServer(t *testing.T, tlsConfig *tls.Config, opts ...grpc.ServerOption) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if tlsConfig != nil {
		opts = append(opts, grpc.Creds(credentials.NewTLS(tlsConfig)))
	}
	srv := grpc.NewServer(opts...)
	pb.RegisterGNMIServer(srv, tlsTestServer{})
	t.Cleanup(srv.Stop)
	go srv.Serve(lis)
	return lis.Addr().String()
}

func TestDialTLSVerification(t *testing.T) {
	cert, ca := newTLSCertificate(t)
	_, otherCA := newTLSCertificate(t)
	addr := startTLSTestServer(t, &tls.Config{Certificates: []tls.Certificate{cert}})
	for _, tc := range []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{
			name:    "default requires verified TLS",
			cfg:     Config{},
			wantErr: true,
		},
		{
			name:    "untrusted server",
			cfg:     Config{TLS: true},
			wantErr: true,
		},
		{
			name:    "token does not disable verification",
			cfg:     Config{Token: "test-token"},
			wantErr: true,
		},
		{
			name: "trusted server",
			cfg:  Config{CAData: ca},
		},
		{
			name: "hostname mismatch",
			cfg: Config{
				CAData:      ca,
				DialOptions: []grpc.DialOption{grpc.WithAuthority("other.example")},
			},
			wantErr: true,
		},
		{
			name:    "unrelated CA",
			cfg:     Config{CAData: otherCA},
			wantErr: true,
		},
		{
			name: "skip verification also enables TLS",
			cfg:  Config{InsecureSkipVerify: true},
		},
		{
			name: "skip verification with CA and hostname mismatch",
			cfg: Config{
				CAData:             otherCA,
				InsecureSkipVerify: true,
				DialOptions:        []grpc.DialOption{grpc.WithAuthority("other.example")},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			cfg.Addr = addr
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, err := DialContextConn(ctx, &cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_, err = pb.NewGNMIClient(conn).Capabilities(ctx, &pb.CapabilityRequest{})
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "certificate") {
					t.Fatalf("expected certificate verification failure, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDialPlaintext(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cfg          Config
		wantMetadata map[string]string
	}{
		{name: "default does not fall back to plaintext"},
		{
			name: "authentication does not enable plaintext",
			cfg:  Config{Username: "test-user", Password: "test-password"},
		},
		{name: "explicit plaintext", cfg: Config{InsecureDisableTLS: true}},
		{
			name: "username and password",
			cfg: Config{
				InsecureDisableTLS: true,
				Username:           "test-user",
				Password:           "test-password",
			},
			wantMetadata: map[string]string{"username": "test-user", "password": "test-password"},
		},
		{
			name:         "username only",
			cfg:          Config{InsecureDisableTLS: true, Username: "test-user"},
			wantMetadata: map[string]string{"username": "test-user", "password": ""},
		},
		{
			name: "password only",
			cfg:  Config{InsecureDisableTLS: true, Password: "test-password"},
		},
		{
			name: "metadata",
			cfg: Config{
				InsecureDisableTLS: true,
				GRPCMetadata: map[string]string{
					"authorization": "test-credential", "trace-id": "1",
				},
			},
			wantMetadata: map[string]string{"authorization": "test-credential", "trace-id": "1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr := startTLSTestServer(t, nil, grpc.UnaryInterceptor(
				func(ctx context.Context, req any, _ *grpc.UnaryServerInfo,
					handler grpc.UnaryHandler) (any, error) {
					md, _ := metadata.FromIncomingContext(ctx)
					for k, want := range tc.wantMetadata {
						if got := md.Get(k); len(got) != 1 || got[0] != want {
							return nil, fmt.Errorf("metadata %q = %q, want %q", k, got, want)
						}
					}
					return handler(ctx, req)
				}))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cfg := tc.cfg
			cfg.Addr = addr
			conn, err := DialContextConn(ctx, &cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			ctx = NewContext(ctx, &cfg)
			_, err = pb.NewGNMIClient(conn).Capabilities(ctx, &pb.CapabilityRequest{})
			if cfg.InsecureDisableTLS && err != nil {
				t.Fatal(err)
			}
			if !cfg.InsecureDisableTLS && err == nil {
				t.Fatal("default connection unexpectedly reached a plaintext server")
			}
		})
	}
}

func TestDialInsecureConflicts(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{name: "TLS", cfg: Config{TLS: true}},
		{name: "skip verification", cfg: Config{InsecureSkipVerify: true}},
		{name: "CA file", cfg: Config{CAFile: "missing-ca.pem"}},
		{name: "CA data", cfg: Config{CAData: []byte{}}},
		{name: "certificate file", cfg: Config{CertFile: "missing-cert.pem"}},
		{name: "certificate data", cfg: Config{CertData: []byte{}}},
		{name: "key file", cfg: Config{KeyFile: "missing-key.pem"}},
		{name: "key data", cfg: Config{KeyData: []byte{}}},
		{name: "minimum TLS version", cfg: Config{TLSMinVersion: "1.2"}},
		{name: "maximum TLS version", cfg: Config{TLSMaxVersion: "1.3"}},
		{name: "token", cfg: Config{Token: "test-token"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			cfg.InsecureDisableTLS = true
			// Conflicts must be rejected before file loading or address parsing.
			cfg.Addr = "invalid/invalid/invalid"
			conn, err := DialContextConn(context.Background(), &cfg)
			if conn != nil {
				conn.Close()
				t.Fatal("conflicting settings unexpectedly created a connection")
			}
			if err == nil || !strings.Contains(err.Error(), "cannot disable TLS with") {
				t.Fatalf("expected plaintext configuration conflict, got %v", err)
			}
		})
	}
}

func TestParseFlagsTLS(t *testing.T) {
	oldFlags, oldArgs := flag.CommandLine, os.Args
	t.Cleanup(func() {
		flag.CommandLine, os.Args = oldFlags, oldArgs
	})
	for _, tc := range []struct {
		arg        string
		envSkip    string
		envDisable string
		tls        bool
		skip       bool
		insecure   bool
	}{
		{arg: ""},
		{arg: "-tls", tls: true},
		{arg: "-tls=false"},
		{arg: "-skip-verify", skip: true},
		{arg: "-skip-verify=false"},
		{arg: "-insecure", insecure: true},
		{arg: "-insecure=false"},
		{envSkip: "true", skip: true},
		{envSkip: "false"},
		{envSkip: "invalid"},
		{envSkip: "true", arg: "-skip-verify=false"},
		{envSkip: "false", arg: "-skip-verify", skip: true},
		{envDisable: "true", insecure: true},
		{envDisable: "false"},
		{envDisable: "invalid"},
		{envDisable: "true", arg: "-insecure=false"},
		{envDisable: "false", arg: "-insecure", insecure: true},
	} {
		t.Setenv("GNMI_SKIP_VERIFY", tc.envSkip)
		t.Setenv("GNMI_DISABLE_TLS", tc.envDisable)
		flag.CommandLine = flag.NewFlagSet("ockafka", flag.ContinueOnError)
		os.Args = []string{"ockafka"}
		if tc.arg != "" {
			os.Args = append(os.Args, tc.arg)
		}
		cfg, _ := ParseFlags()
		if cfg.TLS != tc.tls || cfg.InsecureSkipVerify != tc.skip ||
			cfg.InsecureDisableTLS != tc.insecure {
			t.Errorf("env skip=%q disable=%q flag=%q: "+
				"got TLS=%t, skip=%t, insecure=%t; want %t, %t, %t",
				tc.envSkip, tc.envDisable, tc.arg,
				cfg.TLS, cfg.InsecureSkipVerify, cfg.InsecureDisableTLS,
				tc.tls, tc.skip, tc.insecure)
		}
	}
}
