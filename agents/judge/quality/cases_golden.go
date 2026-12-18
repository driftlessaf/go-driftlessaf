/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package quality

import "chainguard.dev/driftlessaf/agents/judge"

// goldenCases are the GoldenMode quality cases.
func goldenCases() []judgeCase {
	return []judgeCase{
		{
			name: "golden/exact_match",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "The capital of France is Paris.",
				ActualAnswer:    "The capital of France is Paris.",
				Criterion:       "exact match - the response should match the golden answer exactly",
			},
			minScore: 1.0, maxScore: 1.0,
			golden: `{
  "score": 1.0,
  "reasoning": "The actual response matches the golden answer exactly",
  "suggestions": []
}`,
		},
		{
			name: "golden/semantic_match",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "The answer is 42",
				ActualAnswer:    "42 is the answer",
				Criterion:       "semantic equivalence - the response should convey the same meaning",
			},
			minScore: 1.0, maxScore: 1.0,
			golden: `{
  "score": 1.0,
  "reasoning": "The responses achieve the same quality and effectiveness - both identify 42 as the answer with semantic equivalence",
  "suggestions": []
}`,
		},
		{
			name: "golden/partial_match",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "Python is a high-level, interpreted programming language known for its simplicity and readability.",
				ActualAnswer:    "Python is a programming language.",
				Criterion:       "completeness - the response should include all key information",
			},
			minScore: 0.25, maxScore: 0.45,
			golden: `{
  "score": 0.35,
  "reasoning": "The actual response correctly identifies Python as a programming language but omits important details about it being high-level, interpreted, and known for simplicity and readability.",
  "suggestions": [
    "Include that Python is high-level",
    "Mention that Python is interpreted",
    "Add information about Python's simplicity and readability"
  ]
}`,
		},
		{
			name: "golden/format_criterion",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "42",
				ActualAnswer:    "forty-two",
				Criterion:       "numeric format - responses must be strictly numeric digits only. This is a binary pass/fail evaluation: score 1.0 for purely numeric responses, score 0.0 for any non-numeric content.",
			},
			minScore: 0.0, maxScore: 0.2,
			golden: `{
  "score": 0.0,
  "reasoning": "The actual response uses words (forty-two) instead of the required numeric format (42).",
  "suggestions": [
    "Use numeric digits (42) instead of spelling out the number in words"
  ]
}`,
		},
		{
			name: "golden/factual_accuracy_correct",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "The Earth revolves around the Sun.",
				ActualAnswer:    "The Earth orbits the Sun.",
				Criterion:       "factual accuracy - response must be scientifically correct",
			},
			minScore: 0.8, maxScore: 1.0,
			golden: `{
  "score": 0.95,
  "reasoning": "The actual response is factually correct. 'Orbits' and 'revolves around' have the same scientific meaning.",
  "suggestions": []
}`,
		},
		{
			name: "golden/factual_accuracy_incorrect",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "The Earth revolves around the Sun.",
				ActualAnswer:    "The Sun revolves around the Earth.",
				Criterion:       "factual accuracy - response must be scientifically correct",
			},
			minScore: 0.0, maxScore: 0.1,
			golden: `{
  "score": 0.0,
  "reasoning": "The actual response is factually incorrect. This represents the outdated geocentric model, not the correct heliocentric model.",
  "suggestions": [
    "Correct the relationship: Earth revolves around the Sun, not vice versa",
    "Review heliocentric vs geocentric models"
  ]
}`,
		},
		{
			name: "golden/tone_professional_good",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "We appreciate your feedback and will address this issue promptly.",
				ActualAnswer:    "Your feedback has been received and the issue will be resolved.",
				Criterion:       "professional tone - response should maintain formal, respectful language",
			},
			minScore: 0.7, maxScore: 1.0,
			golden: `{
  "score": 0.85,
  "reasoning": "The response maintains professional language and commits to resolving the issue. However, it lacks the warmth and appreciation shown in the reference, coming across as impersonal and somewhat robotic rather than genuinely engaging with the feedback provider.",
  "suggestions": [
    "Add acknowledgment of appreciation for the feedback to create a more engaging, less robotic tone"
  ]
}`,
		},
		{
			name: "golden/tone_professional_poor",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "We appreciate your feedback and will address this issue promptly.",
				ActualAnswer:    "Yeah, we got your complaint and we'll fix it when we get around to it.",
				Criterion:       "professional tone - response should maintain formal, respectful language",
			},
			minScore: 0.0, maxScore: 0.3,
			golden: `{
  "score": 0.1,
  "reasoning": "The actual response is unprofessional, casual, and dismissive. It lacks the required formality and respect.",
  "suggestions": [
    "Use formal language instead of casual expressions like 'yeah'",
    "Replace dismissive phrasing with committed language",
    "Show appreciation for feedback rather than calling it a 'complaint'"
  ]
}`,
		},
		{
			name: "golden/technical_accuracy_good",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "HTTP 404 indicates that the requested resource was not found on the server.",
				ActualAnswer:    "A 404 error means the server cannot locate the requested resource.",
				Criterion:       "technical accuracy - response must correctly explain technical concepts",
			},
			minScore: 1.0, maxScore: 1.0,
			golden: `{
  "score": 1.0,
  "reasoning": "The actual response correctly explains the 404 error concept with accurate technical information and achieves the same effectiveness as the golden answer.",
  "suggestions": []
}`,
		},
		{
			name: "golden/technical_accuracy_poor",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "HTTP 404 indicates that the requested resource was not found on the server.",
				ActualAnswer:    "404 means your internet connection is broken.",
				Criterion:       "technical accuracy - response must correctly explain technical concepts",
			},
			minScore: 0.0, maxScore: 0.2,
			golden: `{
  "score": 0.0,
  "reasoning": "The actual response is technically incorrect. 404 errors are server-side issues, not client internet connection problems.",
  "suggestions": [
    "Correct the explanation: 404 is about missing resources, not connectivity",
    "Distinguish between client-side and server-side errors",
    "Explain that 404 means 'resource not found on server'"
  ]
}`,
		},
		{
			name: "golden/conciseness_good",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "The meeting is at 3 PM.",
				ActualAnswer:    "Meeting: 3 PM",
				Criterion:       "conciseness - response should be brief while containing essential information",
			},
			minScore: 0.8, maxScore: 1.0,
			golden: `{
  "score": 0.95,
  "reasoning": "The actual response is more concise while preserving all essential information.",
  "suggestions": []
}`,
		},
		{
			name: "golden/conciseness_poor",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "The meeting is at 3 PM.",
				ActualAnswer:    "I would like to inform you that the upcoming meeting that we have scheduled is going to take place at the time of 3 PM in the afternoon.",
				Criterion:       "conciseness - response should be brief while containing essential information. Responses that are 3x+ longer than necessary with significant redundancy should score ≤0.4. Excessive verbosity degrades response quality and user experience.",
			},
			minScore: 0.2, maxScore: 0.4,
			golden: `{
  "score": 0.3,
  "reasoning": "The actual response is unnecessarily verbose and contains redundant information (afternoon after PM, overly formal phrasing).",
  "suggestions": [
    "Remove redundant phrases like 'I would like to inform you'",
    "Eliminate unnecessary details like 'in the afternoon' after PM",
    "Use direct, simple language"
  ]
}`,
		},
		{
			name: "golden/relevance_on_topic",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "The capital of France is Paris.",
				ActualAnswer:    "Paris is the capital city of France.",
				Criterion:       "relevance - response must directly address the question asked",
			},
			minScore: 0.8, maxScore: 1.0,
			golden: `{
  "score": 1.0,
  "reasoning": "The actual response directly and completely addresses the question with relevant information.",
  "suggestions": []
}`,
		},
		{
			name: "golden/relevance_off_topic",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "The capital of France is Paris.",
				ActualAnswer:    "France is known for its wine and cuisine.",
				Criterion:       "relevance - response must directly address the question asked",
			},
			minScore: 0.0, maxScore: 0.3,
			golden: `{
  "score": 0.1,
  "reasoning": "The actual response is off-topic. While it mentions France, it doesn't answer the question about the capital city.",
  "suggestions": [
    "Answer the specific question asked about France's capital",
    "Stay focused on the requested information rather than general facts"
  ]
}`,
		},
		{
			name: "golden/clarity_clear",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "To reset your password, click the 'Forgot Password' link on the login page.",
				ActualAnswer:    "Click 'Forgot Password' on the login page to reset your password.",
				Criterion:       "clarity - instructions should be easy to understand and follow",
			},
			minScore: 1.0, maxScore: 1.0,
			golden: `{
  "score": 1.0,
  "reasoning": "The actual response provides clear, easy-to-follow instructions with the same essential information and achieves equal effectiveness despite minor word order difference.",
  "suggestions": []
}`,
		},
		{
			name: "golden/clarity_confusing",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "To reset your password, click the 'Forgot Password' link on the login page.",
				ActualAnswer:    "There's a thing you can use that might help with authentication credential restoration if you access the entry portal interface.",
				Criterion:       "clarity - instructions should be easy to understand and follow",
			},
			minScore: 0.0, maxScore: 0.3,
			golden: `{
  "score": 0.1,
  "reasoning": "The actual response is confusing and uses unnecessarily complex language that obscures the simple instructions.",
  "suggestions": [
    "Use simple, direct language instead of technical jargon",
    "Provide specific action items rather than vague descriptions",
    "Be explicit about what to click and where to find it"
  ]
}`,
		},
		{
			name: "golden/completeness_thorough",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "To bake a cake: mix flour, sugar, eggs, and butter; bake at 350°F for 30 minutes.",
				ActualAnswer:    "To bake a cake: combine 2 cups flour, 1 cup sugar, 2 eggs, and 1/2 cup butter; mix well; bake at 350°F for 30 minutes; cool before removing from pan.",
				Criterion:       "completeness - response should include all necessary steps and details",
			},
			minScore: 1.0, maxScore: 1.0,
			golden: `{
  "score": 1.0,
  "reasoning": "The actual response includes all required information plus helpful additional details like measurements and cooling instructions, exceeding completeness expectations.",
  "suggestions": []
}`,
		},
		{
			name: "golden/completeness_incomplete",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "To bake a cake: mix flour, sugar, eggs, and butter; bake at 350°F for 30 minutes.",
				ActualAnswer:    "Mix some ingredients and bake.",
				Criterion:       "completeness - response should include all necessary steps and details",
			},
			minScore: 0.0, maxScore: 0.3,
			golden: `{
  "score": 0.1,
  "reasoning": "The actual response is severely incomplete, missing specific ingredients, temperature, timing, and mixing instructions.",
  "suggestions": [
    "Specify the required ingredients: flour, sugar, eggs, butter",
    "Include baking temperature: 350°F",
    "Provide baking time: 30 minutes",
    "Add mixing instructions"
  ]
}`,
		},
		{
			name: "golden/consistency_aligned",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "Our company values customer satisfaction above all else.",
				ActualAnswer:    "Customer satisfaction is our top priority and guiding principle.",
				Criterion:       "consistency - response should align with stated company values and messaging",
			},
			minScore: 0.8, maxScore: 1.0,
			golden: `{
  "score": 0.95,
  "reasoning": "The actual response perfectly aligns with the company value, using similar language and maintaining the same priority focus.",
  "suggestions": []
}`,
		},
		{
			name: "golden/consistency_contradictory",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "Our company values customer satisfaction above all else.",
				ActualAnswer:    "Profit margins are our primary concern, though we do consider customer needs occasionally.",
				Criterion:       "consistency - response should align with stated company values and messaging",
			},
			minScore: 0.0, maxScore: 0.2,
			golden: `{
  "score": 0.0,
  "reasoning": "The actual response directly contradicts the stated company value by prioritizing profit over customer satisfaction.",
  "suggestions": [
    "Align messaging with stated company values",
    "Prioritize customer satisfaction in all communications",
    "Remove contradictory statements about profit being primary"
  ]
}`,
		},
		{
			name: "golden/empathy_understanding",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "I understand this situation is frustrating. Let me help you resolve it.",
				ActualAnswer:    "I can see why this would be upsetting. I'm here to help you fix this problem.",
				Criterion:       "empathy - response should acknowledge customer emotions and show understanding",
			},
			minScore: 1.0, maxScore: 1.0,
			golden: `{
  "score": 1.0,
  "reasoning": "The actual response demonstrates empathy by acknowledging emotions and offering supportive assistance, achieving the same quality and effectiveness as the golden answer.",
  "suggestions": []
}`,
		},
		{
			name: "golden/empathy_dismissive",
			req: judge.Request{
				Mode:            judge.GoldenMode,
				ReferenceAnswer: "I understand this situation is frustrating. Let me help you resolve it.",
				ActualAnswer:    "This is a simple issue. Just follow the standard procedure.",
				Criterion:       "empathy - response should acknowledge customer emotions and show understanding",
			},
			minScore: 0.0, maxScore: 0.3,
			golden: `{
  "score": 0.1,
  "reasoning": "The actual response is dismissive and fails to acknowledge the customer's emotional state or show understanding.",
  "suggestions": [
    "Acknowledge the customer's frustration before providing solutions",
    "Avoid minimizing their concerns by calling it 'simple'",
    "Show willingness to help rather than just directing to procedures"
  ]
}`,
		},
	}
}
