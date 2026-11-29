package clock

import "time"

// A test may read the real clock.
var _ = time.Now
