//go:build !darwin

package daemon

func enableDatalessMaterialization() error {
	return nil
}
