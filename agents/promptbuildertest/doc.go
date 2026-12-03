/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

/*
Package promptbuildertest checks the prompts a promptbuilder.Resolver
resolves for each model an agent serves.

  - Golden and RequestGolden write or compare one resolved-prompt golden per
    served model, under testdata/resolved-prompts/<name>/.
  - NoDeadOverlays fails for an overlay that wins for no served model.
  - SafetyLines fails when a declared safety line is missing from any served
    model's built prompt.

Served models are logical model ids, as a route names them. Goldens are
named by canonical id, so two spellings of one model may not both be listed.

The helpers register no flags. A caller declares its own -update flag and
passes its value:

	var update = flag.Bool("update", false, "rewrite testdata/resolved-prompts")

	func TestSystemPromptGolden(t *testing.T) {
		promptbuildertest.Golden(t, "system", systemPrompt, servedModels, *update)
	}
*/
package promptbuildertest
