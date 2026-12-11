//go:build darwin

package daemon

import "testing"

func TestEnableDatalessMaterialization(t *testing.T) {
	orig, err := getDatalessMaterializationPolicy()
	if err != nil {
		t.Fatalf("getDatalessMaterializationPolicy: %v", err)
	}
	t.Cleanup(func() {
		_ = setDatalessMaterializationPolicy(orig)
	})

	if err := setDatalessMaterializationPolicy(iopolMaterializeDatalessFilesOff); err != nil {
		t.Fatalf("set OFF: %v", err)
	}
	got, err := getDatalessMaterializationPolicy()
	if err != nil {
		t.Fatalf("get after OFF: %v", err)
	}
	if got != iopolMaterializeDatalessFilesOff {
		t.Fatalf("policy after OFF = %d, want %d", got, iopolMaterializeDatalessFilesOff)
	}

	if err := enableDatalessMaterialization(); err != nil {
		t.Fatalf("enableDatalessMaterialization: %v", err)
	}
	got, err = getDatalessMaterializationPolicy()
	if err != nil {
		t.Fatalf("get after enable: %v", err)
	}
	if got != iopolMaterializeDatalessFilesOn {
		t.Fatalf("policy after enable = %d, want %d", got, iopolMaterializeDatalessFilesOn)
	}
}
