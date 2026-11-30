// SPDX-License-Identifier: MIT

package timestamp

import (
	"log/slog"
	"time"
)

// sendTimeout bounds every frame a service sends on its own.
const sendTimeout = time.Second

var discard = slog.New(slog.DiscardHandler)
