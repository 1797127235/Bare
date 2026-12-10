package ipc

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseArgsNamedPairs(t *testing.T) {
	got, err := ParseArgs([]string{"--message", "hello", "--n", "42"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatal(err)
	}
	if m["message"] != "hello" {
		t.Errorf("message: want hello, got %v", m["message"])
	}
	if m["n"] != float64(42) {
		t.Errorf("n should parse as number, got %v (%T)", m["n"], m["n"])
	}
}

func TestParseArgsEqualsAndFlags(t *testing.T) {
	got, err := ParseArgs([]string{"--a=1", "--flag", "--b", "x"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	json.Unmarshal(got, &m)
	if m["a"] != float64(1) || m["flag"] != true || m["b"] != "x" {
		t.Errorf("unexpected parse: %v", m)
	}
}

func TestParseArgsFlagBeforeAnotherFlagIsBoolean(t *testing.T) {
	got, err := ParseArgs([]string{"--flag", "--other", "v"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	json.Unmarshal(got, &m)
	if m["flag"] != true || m["other"] != "v" {
		t.Errorf("unexpected parse: %v", m)
	}
}

func TestParseArgsExplicitJSON(t *testing.T) {
	got, err := ParseArgs([]string{"--json", `{"a":[1,2]}`}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"a":[1,2]}` {
		t.Errorf("want raw JSON passthrough, got %s", got)
	}
}

func TestParseArgsInvalidJSONFails(t *testing.T) {
	if _, err := ParseArgs([]string{"--json", `{bad`}, nil); err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}

func TestParseArgsStdinJSON(t *testing.T) {
	got, err := ParseArgs(nil, strings.NewReader(`{"x":1}`))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	json.Unmarshal(got, &m)
	if m["x"] != float64(1) {
		t.Errorf("unexpected stdin parse: %v", m)
	}
}

func TestParseArgsEmptyIsEmptyObject(t *testing.T) {
	got, err := ParseArgs(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "{}" {
		t.Errorf("want {}, got %s", got)
	}
}

func TestParseArgsRejectsNonObjectJSON(t *testing.T) {
	if _, err := ParseArgs([]string{"--json", `[1,2]`}, nil); err == nil {
		t.Fatal("tool arguments must be a JSON object")
	}
}
