package service

import (
	"strconv"
	"time"
)

// holdLife is how long a hold lives: 30 days for lodging and car rental, 7 days for everything else.
func holdLife(mcc string) time.Duration {
	const day = 24 * time.Hour
	n, err := strconv.Atoi(mcc)
	if err == nil && (n == 7011 || n == 7512 || (n >= 3501 && n <= 3999) || (n >= 3351 && n <= 3441)) {
		return 30 * day
	}
	return 7 * day
}
