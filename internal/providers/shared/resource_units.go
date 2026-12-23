package shared

import "math"

func MiBToBytes(mib int64) (int64, bool) {
	const bytesPerMiB = 1 << 20
	if mib < 0 || mib > math.MaxInt64/bytesPerMiB {
		return 0, false
	}
	return mib * bytesPerMiB, true
}
