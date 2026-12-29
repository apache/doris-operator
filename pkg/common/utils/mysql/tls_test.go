// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//   http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package mysql

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// newCertificate returns a certificate for 127.0.0.1 that is its own CA.
func newCertificate(t *testing.T) (certificate, key []byte) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fe"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &private.PublicKey, private)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := x509.MarshalECPrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: encoded})
}

// serveFrontend accepts one login and one ping as an FE does. With a certificate it
// offers TLS. The result says whether the login came over TLS.
func serveFrontend(t *testing.T, certificate, key []byte) (port string, encrypted <-chan bool) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	result := make(chan bool, 1)
	go func() {
		var conn net.Conn
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		send := func(seq byte, body []byte) { _, _ = conn.Write(append([]byte{byte(len(body)), 0, 0, seq}, body...)) }
		read := func() (byte, []byte) {
			head := make([]byte, 4)
			if _, err := io.ReadFull(conn, head); err != nil {
				return 0, nil
			}
			body := make([]byte, int(head[0])|int(head[1])<<8)
			if _, err := io.ReadFull(conn, body); err != nil {
				return 0, nil
			}
			return head[3], body
		}
		ok, capabilities := []byte{0, 0, 0, 2, 0, 0, 0}, byte(0x82)
		if certificate != nil {
			capabilities |= 0x08 // CLIENT_SSL
		}
		hello := append([]byte{10}, "5.7.99\x00\x01\x00\x00\x00abcdefgh\x00"...)
		hello = append(append(hello, 0x09, capabilities, 33, 2, 0, 0x08, 0, 21), make([]byte, 10)...)
		send(0, append(hello, "ijklmnopqrst\x00mysql_native_password\x00"...))
		seq, login := read()
		if certificate != nil && len(login) == 32 { // the request for TLS
			pair, err := tls.X509KeyPair(certificate, key)
			if err != nil {
				return
			}
			conn = tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{pair}})
			seq, login = read()
		}
		if login == nil {
			return
		}
		_, isTLS := conn.(*tls.Conn)
		result <- isTLS
		send(seq+1, ok)
		read()
		send(1, ok)
		read()
	}()
	_, port, err = net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port, result
}

// An FE takes enable_tls over when it restarts. Before that it does not offer TLS, and
// the Operator needs a connection to restart the FEs.
func TestTLSFollowsTheFrontend(t *testing.T) {
	certificate, key := newCertificate(t)
	other, otherKey := newCertificate(t)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "fe-tls", Namespace: "test"}, Data: map[string][]byte{"ca.crt": certificate, "tls.crt": certificate, "tls.key": key}}
	for _, tc := range []struct {
		name                string
		certificate, key    []byte
		connects, encrypted bool
	}{
		{"FE without TLS", nil, nil, true, false},
		{"FE with TLS", certificate, key, true, true},
		{"FE with a certificate of another CA", other, otherKey, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port, encrypted := serveFrontend(t, tc.certificate, tc.key)
			db, err := NewDorisSqlDB(DBConfig{User: "root", Password: "secret", Host: "127.0.0.1", Port: port, Database: "mysql", Timeout: 5 * time.Second},
				&TLSConfig{CAFileName: "ca.crt", ClientCertFileName: "tls.crt", ClientKeyFileName: "tls.key"}, secret)
			if db != nil {
				defer db.Close()
			}
			if (err == nil) != tc.connects {
				t.Fatalf("connected: %t, want %t: %v", err == nil, tc.connects, err)
			}
			if tc.connects {
				if got := <-encrypted; got != tc.encrypted {
					t.Errorf("the login was encrypted: %t, want %t", got, tc.encrypted)
				}
			} else if len(encrypted) != 0 {
				t.Error("the login was sent to an FE that the CA does not know")
			}
		})
	}
}
