//go:build !linux

package cpucache

// fromOS knows nothing where there is no sysfs.
func fromOS() (Sizes, bool) { return Sizes{}, false }

// midr knows nothing either.
func midr() (implementer, part int) { return 0, 0 }
