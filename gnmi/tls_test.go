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
	"math/big"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	pb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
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

func startTLSTestServer(t *testing.T, tlsConfig *tls.Config) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var opts []grpc.ServerOption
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
	addr := startTLSTestServer(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := DialContextConn(ctx, &Config{Addr: addr})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := pb.NewGNMIClient(conn).Capabilities(ctx, &pb.CapabilityRequest{}); err != nil {
		t.Fatal(err)
	}
}

func TestParseFlagsSkipVerify(t *testing.T) {
	oldFlags, oldArgs := flag.CommandLine, os.Args
	t.Cleanup(func() {
		flag.CommandLine, os.Args = oldFlags, oldArgs
	})
	for _, tc := range []struct {
		arg  string
		env  string
		want bool
	}{
		{arg: ""},
		{arg: "-skip-verify", want: true},
		{arg: "-skip-verify=false"},
		{env: "true", want: true},
		{env: "false"},
		{env: "invalid"},
		{env: "true", arg: "-skip-verify=false"},
		{env: "false", arg: "-skip-verify", want: true},
	} {
		t.Setenv("GNMI_SKIP_VERIFY", tc.env)
		flag.CommandLine = flag.NewFlagSet("ockafka", flag.ContinueOnError)
		os.Args = []string{"ockafka"}
		if tc.arg != "" {
			os.Args = append(os.Args, tc.arg)
		}
		cfg, _ := ParseFlags()
		if cfg.InsecureSkipVerify != tc.want {
			t.Errorf("env=%q flag=%q: InsecureSkipVerify = %t, want %t",
				tc.env, tc.arg, cfg.InsecureSkipVerify, tc.want)
		}
	}
}
