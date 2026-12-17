package dns

import (
	"errors"
	"fmt"
	"reflect"
)

const (
	nrptNamespace   = "."
	nrptServer      = "1.1.1.1"
	nrptOverrideDNS = 0x8
)

func verifyNRPT(owner string, values map[string]any) error {
	fields := [...]struct {
		name string
		want any
	}{
		{"ITGRayOwner", owner},
		{"Version", uint64(1)},
		{"Name", []string{nrptNamespace}},
		{"GenericDNSServers", nrptServer},
		{"ConfigOptions", uint64(nrptOverrideDNS)},
	}
	if owner == "" || len(values) == 0 || len(values) > len(fields) {
		return errors.New("cannot establish ownership of NRPT rule")
	}
	for _, field := range fields[:len(values)] {
		if !reflect.DeepEqual(values[field.name], field.want) {
			return fmt.Errorf("NRPT rule changed externally: %s", field.name)
		}
	}
	return nil
}
