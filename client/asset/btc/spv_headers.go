// This code is available on the terms of the project LICENSE.md file,
// also available online at https://blueoakcouncil.org/license/1.0.0.

package btc

import (
	"errors"
	"fmt"
	"os"
	"reflect"
)

// CloseHeaderFiles closes the flat files under a stopped neutrino
// ChainService's header stores (the BlockHeaders and RegFilterHeaders it was
// created with, not a wrapper), which ChainService.Stop leaves open: on Windows
// an open file keeps its folder from being renamed or deleted. A read after the
// close gets an error; os.File allows the close alongside a read, so the store's
// own lock is not needed.
//
// shortcut: neutrino (through v0.17.1) and ltcwallet's spv copy have no Close
// for a header store, so this reaches each store's unexported `file *os.File`
// through reflect and unsafe. A start that fails inside NewChainService, on
// something that CheckSPVFiles does not refuse, still leaves the files open. Drop
// this for a Close upstream once one exists.
func CloseHeaderFiles(stores ...any) error {
	osFileType := reflect.TypeOf((*os.File)(nil))
	var errs []error
	for _, s := range stores {
		file, err := func() (*os.File, error) {
			v := reflect.ValueOf(s)
			for v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer {
				v = v.Elem() // a nil one gives a zero Value, refused below
			}
			if v.Kind() != reflect.Struct {
				return nil, fmt.Errorf("header store %T is nil or not a struct", s)
			}
			sf, ok := v.Type().FieldByName("file")
			if !ok || sf.Type != osFileType {
				return nil, fmt.Errorf("header store %T has no file *os.File field", s)
			}
			f, err := v.FieldByIndexErr(sf.Index)
			if err != nil {
				return nil, fmt.Errorf("header store %T: file field not reachable: %w", s, err)
			}
			file := (*os.File)(f.UnsafePointer())
			if file == nil {
				return nil, fmt.Errorf("header store %T has a nil file", s)
			}
			return file, nil
		}()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := file.Close(); err != nil {
			errs = append(errs, fmt.Errorf("closing %s: %w", file.Name(), err))
		}
	}
	return errors.Join(errs...)
}
