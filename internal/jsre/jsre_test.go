// Copyright 2015 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package jsre

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/dop251/goja"
)

type testNativeObjectBinding struct {
	vm *goja.Runtime
}

type msg struct {
	Msg string
}

func (no *testNativeObjectBinding) TestMethod(call goja.FunctionCall) goja.Value {
	m := call.Argument(0).ToString().String()
	return no.vm.ToValue(&msg{m})
}

func newWithTestJS(t *testing.T, testjs string) *JSRE {
	dir := t.TempDir()
	if testjs != "" {
		if err := os.WriteFile(filepath.Join(dir, "test.js"), []byte(testjs), os.ModePerm); err != nil {
			t.Fatal("cannot create test.js:", err)
		}
	}
	jsre := New(dir, os.Stdout)
	return jsre
}

func TestExec(t *testing.T) {
	t.Parallel()

	jsre := newWithTestJS(t, `msg = "testMsg"`)

	err := jsre.Exec("test.js")
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	val, err := jsre.Run("msg")
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	if val.ExportType().Kind() != reflect.String {
		t.Errorf("expected string value, got %v", val)
	}
	exp := "testMsg"
	got := val.ToString().String()
	if exp != got {
		t.Errorf("expected '%v', got '%v'", exp, got)
	}
	jsre.Stop(false)
}

func TestNatto(t *testing.T) {
	t.Parallel()

	jsre := newWithTestJS(t, `setTimeout(function(){msg = "testMsg"}, 1);`)

	err := jsre.Exec("test.js")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	val, err := jsre.Run("msg")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if val.ExportType().Kind() != reflect.String {
		t.Fatalf("expected string value, got %v", val)
	}
	exp := "testMsg"
	got := val.ToString().String()
	if exp != got {
		t.Fatalf("expected '%v', got '%v'", exp, got)
	}
	jsre.Stop(false)
}

func TestBind(t *testing.T) {
	t.Parallel()

	jsre := New("", os.Stdout)
	defer jsre.Stop(false)

	jsre.Set("no", &testNativeObjectBinding{vm: jsre.vm})

	_, err := jsre.Run(`no.TestMethod("testMsg")`)
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
}

func TestLoadScript(t *testing.T) {
	t.Parallel()

	jsre := newWithTestJS(t, `msg = "testMsg"`)

	_, err := jsre.Run(`loadScript("test.js")`)
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	val, err := jsre.Run("msg")
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	if val.ExportType().Kind() != reflect.String {
		t.Errorf("expected string value, got %v", val)
	}
	exp := "testMsg"
	got := val.ToString().String()
	if exp != got {
		t.Errorf("expected '%v', got '%v'", exp, got)
	}
	jsre.Stop(false)
}

func TestTimerArguments(t *testing.T) {
	t.Parallel()

	re := New("", os.Stdout)
	_, err := re.Run(`
		var ran = false, threw = false;
		setTimeout(function() { ran = true });
		try { setTimeout("x", 1) } catch (e) { threw = e instanceof TypeError }
	`)
	if err != nil {
		t.Fatal(err)
	}
	re.Stop(true)
	if !re.vm.Get("ran").ToBoolean() {
		t.Error("timer without a delay did not run")
	}
	if !re.vm.Get("threw").ToBoolean() {
		t.Error("non-function callback did not throw a TypeError")
	}
}

func TestTimerArgumentsCopied(t *testing.T) {
	t.Parallel()

	// The public setTimeout/setInterval copy their arguments via apply, so call
	// the native functions directly (and via call) and then overwrite the VM
	// stack with another call before the timers fire.
	re := New("", os.Stdout)
	_, err := re.Run(`
		var timeout, interval;
		_setTimeout(function(a, b) { timeout = [a, b] }, 1, "a", "b");
		var id = _setInterval.call(null, function(a) { interval = [a]; clearInterval(id) }, 1, "c");
		(function(x, y, z, w) { return [x, y, z, w] })("X", "Y", "Z", "W");
	`)
	if err != nil {
		t.Fatal(err)
	}
	re.Stop(true)
	if got := re.vm.Get("timeout").Export(); !reflect.DeepEqual(got, []interface{}{"a", "b"}) {
		t.Errorf("wrong timeout arguments: %v", got)
	}
	if got := re.vm.Get("interval").Export(); !reflect.DeepEqual(got, []interface{}{"c"}) {
		t.Errorf("wrong interval arguments: %v", got)
	}
}
