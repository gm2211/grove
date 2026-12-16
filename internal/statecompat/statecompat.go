// Package statecompat checks that an older grove can load what this one saves. An update that fails
// goes back to the grove before it, which then starts on files the newer one wrote: if it can't read
// them, going back makes things worse.
//
// The same test runs in two source trees (scripts/check-old-reads-new.sh). In this one it saves each
// file with every field set; in the previous release's it loads that file with that release's code
// and compares every field that release knows. A field added here is filled in without anyone
// remembering to, and a renamed or retyped one fails.
package statecompat

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// WriteEnv and ReadEnv name the directory the files are saved to or loaded from. With neither set,
// the test saves and loads in one go.
const (
	WriteEnv = "GROVE_STATECOMPAT_WRITE"
	ReadEnv  = "GROVE_STATECOMPAT_READ"
)

// Check saves a filled T as file, loads it, or both. fix sets the fields that only take certain
// values; it runs in both trees. A version number comes from the package's own constant, so that
// raising it shows up here if the previous release would refuse the file.
func Check[T any](t *testing.T, file string, fix func(*T), save func(path string, v T) error, load func(path string) (T, error)) {
	t.Helper()
	var want T
	fill(reflect.ValueOf(&want).Elem(), file, 0)
	if fix != nil {
		fix(&want)
	}
	write, read := os.Getenv(WriteEnv), os.Getenv(ReadEnv)
	if write == "" && read == "" {
		write = t.TempDir()
		read = write
	}
	if write != "" {
		if err := save(filepath.Join(write, file), want); err != nil {
			t.Fatalf("save %s: %v", file, err)
		}
	}
	if read == "" {
		return
	}
	path := filepath.Join(read, file)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the newer grove no longer saves %s: %v", file, err)
	}
	got, err := load(path)
	if err != nil {
		t.Fatalf("load %s: %v", file, err)
	}
	g, _ := json.MarshalIndent(got, "", "  ")
	w, _ := json.MarshalIndent(want, "", "  ")
	if string(g) != string(w) {
		t.Errorf("%s came back changed.\ngot  %s\nwant %s", file, g, w)
	}
}

var at = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

// fill sets every exported field in v from its name, so two trees agree on the fields they share.
func fill(v reflect.Value, name string, depth int) {
	if depth > 12 || !v.CanSet() {
		return
	}
	switch v.Interface().(type) {
	case time.Time:
		v.Set(reflect.ValueOf(at))
		return
	case json.RawMessage:
		v.Set(reflect.ValueOf(json.RawMessage(`"` + name + `"`)))
		return
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(name)
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(int64(len(name)))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(uint64(len(name)))
	case reflect.Float32, reflect.Float64:
		v.SetFloat(float64(len(name)) + 0.5)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem(), name, depth+1)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0), name, depth+1)
	case reflect.Array:
		for i := range v.Len() {
			fill(v.Index(i), name, depth+1)
		}
	case reflect.Map:
		key, val := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fill(key, name, depth+1)
		fill(val, name, depth+1)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(key, val)
	case reflect.Struct:
		for i := range v.NumField() {
			if f := v.Type().Field(i); f.IsExported() {
				fill(v.Field(i), f.Name, depth+1)
			}
		}
	}
}
