// Copyright 2022 Franklin "Snaipe" Mathieu.
//
// Use of this source code is governed by the MIT license that can be
// found in the LICENSE file.

package boa

import (
	"io/fs"
	"reflect"
	"testing"
	"testing/fstest"
)

func TestNoFilesWithEnv(t *testing.T) {
	// Test that the automatic population from environment variables
	// still work when there are no matching configs

	type Config struct {
		Prefixed   string
		Unprefixed string `env:"UNPREFIXED"`
	}

	SetOptions(
		AutomaticEnv("BOA"),
		Environ([]string{"BOA_PREFIXED=foo", "UNPREFIXED=bar"}),
	)

	var config Config

	err := Load("boa_can_never_match", &config)
	if err != nil {
		t.Fatal(err)
	}

	if config.Prefixed != "foo" {
		t.Fatalf("expected foo, got %q", config.Prefixed)
	}
	if config.Unprefixed != "bar" {
		t.Fatalf("expected bar, got %q", config.Unprefixed)
	}
}

func TestMergeTOMLArraysOfTables(t *testing.T) {
	type Rule struct {
		Name string
	}
	type Group struct {
		Name  string
		Rules []Rule
	}
	type Config struct {
		Groups []Group
		Rules  []Rule
		Values []string
	}

	paths := []fs.FS{
		fstest.MapFS{
			"config.toml": &fstest.MapFile{Data: []byte(`
values = ["default"]

[[groups]]
name = "default"

[[groups.rules]]
name = "default-nested"

[[rules]]
name = "default-first"

[[rules]]
name = "default-second"
`)},
		},
		fstest.MapFS{
			"config.toml": &fstest.MapFile{Data: []byte(`
values = ["override"]

[[groups]]
name = "override"

[[groups.rules]]
name = "override-nested"

[[rules]]
name = "override"
`)},
		},
	}

	var config Config
	files := Open("config", paths...)
	defer files.Close()
	if err := NewDecoder(files).Decode(&config); err != nil {
		t.Fatal(err)
	}

	wantRules := []Rule{
		{Name: "default-first"},
		{Name: "default-second"},
		{Name: "override"},
	}
	if !reflect.DeepEqual(config.Rules, wantRules) {
		t.Errorf("rules: got %#v, want %#v", config.Rules, wantRules)
	}
	wantGroups := []Group{
		{Name: "default", Rules: []Rule{{Name: "default-nested"}}},
		{Name: "override", Rules: []Rule{{Name: "override-nested"}}},
	}
	if !reflect.DeepEqual(config.Groups, wantGroups) {
		t.Errorf("groups: got %#v, want %#v", config.Groups, wantGroups)
	}

	wantValues := []string{"override"}
	if !reflect.DeepEqual(config.Values, wantValues) {
		t.Errorf("values: got %#v, want %#v", config.Values, wantValues)
	}
}
