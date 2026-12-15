//go:build windows

package wintun

import (
	"crypto/md5"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestAdapterGUIDMatchesSingTun(t *testing.T) {
	const name = "ITGRay-TUN"
	sum := md5.Sum([]byte("wintun" + name))
	want := (*windows.GUID)(unsafe.Pointer(&sum[0]))
	got := adapterGUID(name)
	if *got != *want {
		t.Fatalf("GUID=%v, want %v", *got, *want)
	}
}
