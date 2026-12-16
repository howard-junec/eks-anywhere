package e2e

import "testing"

func TestSelectSmokeVendor(t *testing.T) {
	data := []byte("hostname,ip_address,netmask,gateway,nameservers,mac,disk,labels,vendor\nfixture-a,192.0.2.1,255.255.255.0,192.0.2.254,192.0.2.53,02:00:00:00:00:01,/dev/vda,,Dell\nfixture-b,192.0.2.2,255.255.255.0,192.0.2.254,192.0.2.53,02:00:00:00:00:02,/dev/vda,,HPE\nfixture-c,192.0.2.3,255.255.255.0,192.0.2.254,192.0.2.53,02:00:00:00:00:03,/dev/vda,,Other\n")
	pool, err := smokeHardwarePool(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ filter, host string }{{"hp", "fixture-b"}, {"dell", "fixture-a"}} {
		eligible, err := selectSmokeVendor(pool, tc.filter)
		if err != nil || len(eligible) != 1 || eligible[0].Hostname != tc.host {
			t.Fatalf("failed positive vendor filter %s", tc.filter)
		}
		catalogue := newHardwareCatalogue(eligible)
		reserved, err := catalogue.reserveHardware(1)
		if err != nil || len(reserved) != 1 || len(catalogue.hws) != 0 {
			t.Fatal("normal reservation did not consume the selected machine")
		}
		catalogue.releaseHardware(reserved)
		if len(catalogue.hws) != 1 {
			t.Fatal("normal release did not return machine")
		}
	}
	if got, err := selectSmokeVendor(pool, ""); err != nil || len(got) != 3 {
		t.Fatal("default selection must retain the whole pool")
	}
	if _, err := selectSmokeVendor(pool, "fixture-a"); err == nil {
		t.Fatal("selecting a specific host must fail")
	}
	if _, err := selectSmokeVendor(pool[2:], "hp"); err == nil {
		t.Fatal("a missing vendor must fail before reserving any hardware")
	}
}
