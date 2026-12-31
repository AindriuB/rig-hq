//go:build !darwin

package install

// diskCase has no system question to ask here, so it looks an entry up.
func diskCase(dir string) Case { return lookupCase(dir) }
