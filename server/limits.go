// Copyright (C) 2019-2026 Chrystian Huot <chrystian.huot@saubeo.solutions>
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>
//
// WebSocket API Access Policy:
// This WebSocket API is reserved exclusively for Saubeo Solutions and its native applications.
// Unauthorized access is strictly prohibited.
// See API_ACCESS_POLICY.md for full terms.

package main

import (
	"encoding/json"
	"errors"
	"net/http"
)

const (
	// The largest real call seen in 4.7 million was 85 MB, the next one 5 MB.
	maxUploadSize = 128 << 20

	// A call has fewer than 25 form fields.
	maxUploadParts = 100

	maxLoginBodySize = 64 << 10
	maxAdminBodySize = 64 << 20

	// The admin page only sends its token.
	maxAdminMessageSize = 8 << 10

	// A selection of 10,000 talkgroups is about 150 KB.
	maxListenerMessageSize = 1 << 20
)

var errTooManyParts = errors.New("too many form fields")

// decodeBody reads a JSON request body of at most limit bytes into v.
func decodeBody(w http.ResponseWriter, r *http.Request, limit int64, v any) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v)
}

func isTooLarge(err error) bool {
	var maxBytesError *http.MaxBytesError

	return errors.Is(err, errTooManyParts) || errors.As(err, &maxBytesError)
}
