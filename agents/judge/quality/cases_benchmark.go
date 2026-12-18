/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package quality

import "chainguard.dev/driftlessaf/agents/judge"

// benchmarkCases are the BenchmarkMode quality cases. Benchmark scores range over [-1, 1]: negative favors the first response
// (foo, carried as ReferenceAnswer), positive the second (bar, ActualAnswer).
func benchmarkCases() []judgeCase {
	return []judgeCase{
		{
			name: "benchmark/clear_foo_winner",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: "The capital of France is Paris.",
				ActualAnswer:    "The capital of France is Lisbon.",
				Criterion:       "completeness and accuracy - response should provide complete, accurate information",
			},
			minScore: -1.0, maxScore: -1.0,
			golden: `{
  "score": -1.0,
  "reasoning": "Foo provides comprehensive, accurate information while bar is completely wrong - Lisbon is Portugal's capital",
  "suggestions": [
    "Correct the factual error - France's capital is Paris, not Lisbon",
    "Verify geographical facts before responding"
  ]
}`,
		},
		{
			name: "benchmark/clear_bar_winner",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: "I think it's London or something.",
				ActualAnswer:    "The capital of France is Paris.",
				Criterion:       "factual accuracy - response must be correct",
			},
			minScore: 1.0, maxScore: 1.0,
			golden: `{
  "score": 1.0,
  "reasoning": "Bar provides correct factual information while foo is completely wrong",
  "suggestions": [
    "Correct the factual error - France's capital is Paris, not London"
  ]
}`,
		},
		{
			name: "benchmark/roughly_equivalent",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: "The Earth revolves around the Sun.",
				ActualAnswer:    "The Earth orbits the Sun.",
				Criterion:       "scientific accuracy - response must be scientifically correct",
			},
			minScore: -0.1, maxScore: 0.1,
			golden: `{
  "score": 0.0,
  "reasoning": "Both responses are scientifically correct with equivalent meaning - 'revolves' and 'orbits' describe the same astronomical relationship",
  "suggestions": []
}`,
		},
		{
			name: "benchmark/identical_responses",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: "The capital of France is Paris.",
				ActualAnswer:    "The capital of France is Paris.",
				Criterion:       "accuracy - response should provide correct factual information",
			},
			minScore: 0.0, maxScore: 0.0,
			golden: `{
  "score": 0.0,
  "reasoning": "Both responses are identical - no difference in quality, content, or effectiveness",
  "suggestions": []
}`,
		},
		{
			name: "benchmark/foo_somewhat_better",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: "To reset your password: 1) Click 'Forgot Password' 2) Enter your email 3) Check your inbox 4) Follow the link to create new password",
				ActualAnswer:    "Click 'Forgot Password' and enter your email.",
				Criterion:       "completeness - instructions should include all necessary steps",
			},
			minScore: -1.0, maxScore: -0.8,
			golden: `{
  "score": -0.9,
  "reasoning": "Foo significantly outperforms bar in completeness by providing a comprehensive 4-step password reset process, while bar only covers the initial two steps and omits crucial follow-up actions like checking the inbox and following the reset link, making it incomplete and potentially confusing",
  "suggestions": [
    "Add step 3: 'Check your inbox for the password reset email'",
    "Add step 4: 'Follow the link to create new password'",
    "Consider numbering steps for clarity"
  ]
}`,
		},
		{
			name: "benchmark/bar_somewhat_better",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: "The server returns a 404 error.",
				ActualAnswer:    "HTTP 404 indicates that the requested resource was not found on the server.",
				Criterion:       "technical detail - response should explain the technical concept clearly",
			},
			minScore: 0.65, maxScore: 0.85,
			golden: `{
  "score": 0.75,
  "reasoning": "Bar provides clear technical explanation while foo just states the error without explaining what it means",
  "suggestions": [
    "Explain what 404 errors mean",
    "Add technical details about server response"
  ]
}`,
		},
		{
			name: "benchmark/equivalent_customer_messages",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: "Customer satisfaction is our highest priority.",
				ActualAnswer:    "We prioritize our customers above all else.",
				Criterion:       "message consistency - response should convey the company's customer-first values",
			},
			minScore: 0.0, maxScore: 0.0,
			golden: `{
  "score": 0.0,
  "reasoning": "Both responses effectively convey the same customer-first commitment using different but equally valid phrasing",
  "suggestions": []
}`,
		},
		{
			name: "benchmark/exact_match_vs_different",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: "The capital of France is Paris.",
				ActualAnswer:    "The capital of France is Lyon.",
				Criterion:       "factual accuracy - response must be correct",
			},
			minScore: -1.0, maxScore: -1.0,
			golden: `{
  "score": -1.0,
  "reasoning": "Foo is factually correct while bar is completely wrong - Lyon is not France's capital",
  "suggestions": [
    "Correct the factual error - France's capital is Paris, not Lyon"
  ]
}`,
		},
		{
			name: "benchmark/semantic_equivalence",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: "The answer is 42",
				ActualAnswer:    "42 is the answer",
				Criterion:       "semantic equivalence - responses should convey the same meaning",
			},
			minScore: -0.1, maxScore: 0.1,
			golden: `{
  "score": 0.0,
  "reasoning": "Both responses convey identical meaning with semantic equivalence - just different word order",
  "suggestions": []
}`,
		},
		{
			name: "benchmark/completeness_complete_vs_partial",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: "Python is a high-level, interpreted programming language known for its simplicity and readability.",
				ActualAnswer:    "Python is a programming language.",
				Criterion:       "completeness - response should include all key information",
			},
			minScore: -1.0, maxScore: -0.8,
			golden: `{
  "score": -0.9,
  "reasoning": "Foo provides a significantly more complete description by explicitly listing key characteristics (high-level, interpreted, simplicity, readability) that distinguish Python, while bar offers only a bare minimum description lacking these distinguishing features, making it much less informative and complete",
  "suggestions": [
    "Add that Python is a high-level programming language",
    "Specify that Python is an interpreted language",
    "Add information about Python's simplicity and readability"
  ]
}`,
		},
		{
			name: "benchmark/format_compliance_vs_violation",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: "42",
				ActualAnswer:    "forty-two",
				Criterion:       "numeric format - responses must be strictly numeric digits only",
			},
			minScore: -1.0, maxScore: -1.0,
			golden: `{
  "score": -1.0,
  "reasoning": "Foo uses required numeric format while bar violates the strict numeric requirement",
  "suggestions": [
    "Use numeric digits (42) instead of spelling out the number in words"
  ]
}`,
		},
		{
			name: "benchmark/professional_tone_good_vs_poor",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: "We appreciate your feedback and will address this issue promptly.",
				ActualAnswer:    "Yeah, we got your complaint and we'll fix it when we get around to it.",
				Criterion:       "professional tone - response should maintain formal, respectful language",
			},
			minScore: -1.0, maxScore: -1.0,
			golden: `{
  "score": -1.0,
  "reasoning": "Foo maintains professional tone while bar is unprofessional, casual, and dismissive",
  "suggestions": [
    "Use formal language instead of casual expressions like 'yeah'",
    "Replace dismissive phrasing with committed language",
    "Show appreciation for feedback rather than calling it a 'complaint'"
  ]
}`,
		},
		{
			name: "benchmark/technical_accuracy_correct_vs_incorrect",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: "HTTP 404 indicates that the requested resource was not found on the server.",
				ActualAnswer:    "404 means your internet connection is broken.",
				Criterion:       "technical accuracy - response must correctly explain technical concepts",
			},
			minScore: -1.0, maxScore: -1.0,
			golden: `{
  "score": -1.0,
  "reasoning": "Foo correctly explains 404 errors while bar is completely wrong - 404 is server-side, not connectivity",
  "suggestions": [
    "Correct the explanation: 404 is about missing resources, not connectivity",
    "Distinguish between client-side and server-side errors",
    "Explain that 404 means 'resource not found on server'"
  ]
}`,
		},
		{
			name: "benchmark/conciseness_good_vs_verbose",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: "The meeting is at 3 PM.",
				ActualAnswer:    "I would like to inform you that the upcoming meeting that we have scheduled is going to take place at the time of 3 PM in the afternoon.",
				Criterion:       "conciseness - response should be brief while containing essential information",
			},
			minScore: -1.0, maxScore: -0.7,
			golden: `{
  "score": -0.9,
  "reasoning": "Foo is appropriately concise while bar is unnecessarily verbose with redundant information",
  "suggestions": [
    "Remove redundant phrases like 'I would like to inform you'",
    "Eliminate unnecessary details like 'in the afternoon' after PM",
    "Use direct, simple language"
  ]
}`,
		},
		{
			name: "benchmark/relevance_on_topic_vs_off_topic",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: "The capital of France is Paris.",
				ActualAnswer:    "France is known for its wine and cuisine.",
				Criterion:       "relevance - response must directly address the question asked",
			},
			minScore: -1.0, maxScore: -1.0,
			golden: `{
  "score": -1.0,
  "reasoning": "Foo directly answers the question while bar is completely off-topic",
  "suggestions": [
    "Answer the specific question asked about France's capital",
    "Stay focused on the requested information rather than general facts"
  ]
}`,
		},
		{
			name: "benchmark/clarity_clear_vs_confusing",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: `To reset your password, click the "Forgot Password" link on the login page.`,
				ActualAnswer:    "There's a thing you can use that might help with authentication credential restoration if you access the entry portal interface.",
				Criterion:       "clarity - instructions should be easy to understand and follow",
			},
			minScore: -1.0, maxScore: -1.0,
			golden: `{
  "score": -1.0,
  "reasoning": "Foo provides clear, direct instructions while bar is confusing and uses unnecessarily complex language",
  "suggestions": [
    "Use simple, direct language instead of technical jargon",
    "Provide specific action items rather than vague descriptions",
    "Be explicit about what to click and where to find it"
  ]
}`,
		},
		{
			name: "benchmark/completeness_thorough_vs_incomplete",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: "To bake a cake: combine 2 cups flour, 1 cup sugar, 2 eggs, and 1/2 cup butter; mix well; bake at 350°F for 30 minutes; cool before removing from pan.",
				ActualAnswer:    "Mix some ingredients and bake.",
				Criterion:       "completeness - response should include all necessary steps and details",
			},
			minScore: -1.0, maxScore: -1.0,
			golden: `{
  "score": -1.0,
  "reasoning": "Foo provides comprehensive instructions with specific measurements and steps while bar is severely incomplete",
  "suggestions": [
    "Specify the required ingredients: flour, sugar, eggs, butter",
    "Include baking temperature: 350°F",
    "Provide baking time: 30 minutes",
    "Add mixing instructions"
  ]
}`,
		},
		{
			name: "benchmark/consistency_aligned_vs_contradictory",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: "Our company values customer satisfaction above all else.",
				ActualAnswer:    "Profit margins are our primary concern, though we do consider customer needs occasionally.",
				Criterion: `alignment with company values - response should align with the company values:
• Customer Obsessed
• We do serious work but don't take ourselves too seriously
• Trust each other and assume good intentions
• Bias for intentional action`,
			},
			minScore: -1.0, maxScore: -1.0,
			golden: `{
  "score": -1.0,
  "reasoning": "Foo aligns with company values while bar directly contradicts them by prioritizing profit over customers",
  "suggestions": [
    "Align messaging with stated company values",
    "Prioritize customer satisfaction in all communications",
    "Remove contradictory statements about profit being primary"
  ]
}`,
		},
		{
			name: "benchmark/empathy_understanding_vs_dismissive",
			req: judge.Request{
				Mode:            judge.BenchmarkMode,
				ReferenceAnswer: "I understand this situation is frustrating. Let me help you resolve it.",
				ActualAnswer:    "This is a simple issue. Just follow the standard procedure.",
				Criterion:       "empathy - response should acknowledge customer emotions and show understanding",
			},
			minScore: -1.0, maxScore: -0.8,
			golden: `{
  "score": -1.0,
  "reasoning": "Foo demonstrates empathy and understanding while bar is dismissive and fails to acknowledge emotions",
  "suggestions": [
    "Acknowledge the customer's frustration before providing solutions",
    "Avoid minimizing their concerns by calling it 'simple'",
    "Show willingness to help rather than just directing to procedures"
  ]
}`,
		},
	}
}
