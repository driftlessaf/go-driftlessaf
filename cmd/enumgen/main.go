/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Command enumgen writes the JSONSchemaExtend method of a string enum type
// declared in the current directory, from the comments on its constants. Run
// it from a go:generate directive beside the type:
//
//	//go:generate go run chainguard.dev/driftlessaf/cmd/enumgen -type Colour -output colour_schema.go
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"chainguard.dev/driftlessaf/agents/schema/enumgen"
)

// missingFlagError reports a required flag that was not set.
type missingFlagError struct {
	Flag string
}

func (e *missingFlagError) Error() string {
	return fmt.Sprintf("-%s is required", e.Flag)
}

func main() {
	typeName := flag.String("type", "", "name of the enum type")
	output := flag.String("output", "", "file to write")
	flag.Parse()

	err := run(".", *typeName, *output)
	if err == nil {
		return
	}

	fmt.Fprintf(os.Stderr, "enumgen: %v\n", err)
	if _, ok := errors.AsType[*missingFlagError](err); ok {
		flag.Usage()
		os.Exit(2)
	}
	os.Exit(1)
}

// run writes the JSONSchemaExtend method of typeName, a string enum type
// declared in the package in dir, to output.
func run(dir, typeName, output string) error {
	if typeName == "" {
		return &missingFlagError{Flag: "type"}
	}
	if output == "" {
		return &missingFlagError{Flag: "output"}
	}

	src, err := enumgen.Generate(dir, typeName)
	if err != nil {
		return err
	}

	f, err := os.Create(output)
	if err != nil {
		return err
	}
	if _, err := f.Write(src); err != nil {
		return errors.Join(err, f.Close())
	}
	return f.Close()
}
