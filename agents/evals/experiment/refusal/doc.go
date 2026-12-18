/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package refusal provides the [NoRefusal] scorer, which reports the cases in
// which a model safety classifier declined a call.
//
// The scorer matches claudeexecutor.RefusalError, so this package links the
// Claude executor and the Anthropic SDK. Moved into package experiment, the
// scorer would make every importer of experiment link them too. Keeping it
// here lets a program that must not link model-calling code, such as a tool
// that only gates or reports on eval results, import experiment.
package refusal
