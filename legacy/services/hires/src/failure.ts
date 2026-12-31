// Why the AI provider failed, in words of our own: in a memory that everyone shares, the provider's can quote anyone.

// How providers say that they refuse what they were given, when the status does not: with a 403, or in an answer that began.
export const ABOUT_CONTENT = /^Google prompt blocked:|invalid[_ ]prompt|\b(?:prompt|input|content)\b[^.]{0,40}\b(?:flagged|violat)/i;

// Some providers say with a 400 that the account cannot pay. That is about no message.
export const UNPAID = /credit balance|billing[\w ]* limit|current quota|insufficient[_ ](funds|balance|credit|quota)|payment required/i;

// And some, such as Google, that the key is wrong.
const WRONG_KEY = /\b(?:incorrect|invalid)\b[^.]{0,20}\bapi[ _-]?key|\bapi[ _-]?key not valid/i;

export const STOPPED_ANSWER = "The provider stopped this answer: ";

export function sharedFailure(error: string): string {
	const said = error.replace(/^model_error: (?:Compaction failed: Summarization failed: )?/, "");
	const status = /^(?:[\w.-]+ API error \(|\{"error":\{"code":)?(\d{3})\b/.exec(said)?.[1];
	if (said.startsWith(STOPPED_ANSWER) || ABOUT_CONTENT.test(said)) return "The AI provider refused something it was given.";
	if (status === "402" || UNPAID.test(said)) return "The AI provider says the account is out of credit, or over its limit.";
	if (status === "401" || WRONG_KEY.test(said)) return "The AI provider did not accept the API key.";
	if (status === "403") return "The AI provider did not allow this request.";
	if (status === "404") return "The AI provider does not have this model.";
	if (status === "429") return "The AI provider takes no more requests for now. Try again later.";
	return "The AI provider could not complete the turn.";
}
