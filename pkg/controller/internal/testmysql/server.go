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

// Package testmysql speaks the MySQL protocol for the tests that play the FE of Doris.
// The Operator does not use it.
package testmysql

import (
	"encoding/binary"
	"errors"
	"io"
	"maps"
	"net"
	"slices"
)

// ErrLost makes Serve close the connection instead of an answer.
var ErrLost = errors.New("the answer is lost")

// Serve answers the statements of one connection until the client closes it, or refuses
// the login. Each row maps the names of the same columns to their values. A failed
// statement gets the text of the error.
func Serve(c net.Conn, denied bool, answer func(statement string) ([]map[string]string, error)) {
	defer c.Close()
	send := func(seq byte, body []byte) {
		n := len(body)
		_, _ = c.Write(append([]byte{byte(n), byte(n >> 8), byte(n >> 16), seq}, body...))
	}
	read := func() []byte {
		head := make([]byte, 4)
		if _, err := io.ReadFull(c, head); err != nil {
			return nil
		}
		body := make([]byte, int(head[0])|int(head[1])<<8|int(head[2])<<16)
		if _, err := io.ReadFull(c, body); err != nil {
			return nil
		}
		return body
	}
	fail := func(seq byte, code uint16, message string) {
		send(seq, append(binary.LittleEndian.AppendUint16([]byte{0xff}, code), "#HY000"+message...))
	}
	text := func(s string) []byte { return append([]byte{0xfc, byte(len(s)), byte(len(s) >> 8)}, s...) }
	ok := []byte{0, 0, 0, 2, 0, 0, 0}

	hello := append([]byte{10}, "5.7.99\x00\x01\x00\x00\x00abcdefgh\x00"...)
	hello = append(hello, 0x09, 0x82, 33, 2, 0, 0x08, 0, 21)
	hello = append(hello, make([]byte, 10)...)
	send(0, append(hello, "ijklmnopqrst\x00mysql_native_password\x00"...))
	if read() == nil {
		return
	}
	if denied {
		fail(2, 1045, "Access denied")
		return
	}
	send(2, ok)
	for {
		request := read()
		if len(request) == 0 || request[0] == 1 {
			return
		}
		if request[0] != 3 {
			send(1, ok)
			continue
		}
		rows, err := answer(string(request[1:]))
		if errors.Is(err, ErrLost) {
			return
		}
		if err != nil {
			fail(1, 1105, err.Error())
			continue
		}
		if len(rows) == 0 {
			send(1, ok)
			continue
		}
		columns := slices.Sorted(maps.Keys(rows[0]))
		seq := byte(1)
		next := func(body []byte) { send(seq, body); seq++ }
		next([]byte{byte(len(columns))})
		for _, name := range columns {
			next(slices.Concat(text("def"), []byte{0, 0, 0}, text(name), []byte{0, 12, 33, 0, 255, 255, 0, 0, 253, 0, 0, 0, 0, 0}))
		}
		end := []byte{0xfe, 0, 0, 2, 0}
		next(end)
		for _, row := range rows {
			var body []byte
			for _, name := range columns {
				body = append(body, text(row[name])...)
			}
			next(body)
		}
		next(end)
	}
}
