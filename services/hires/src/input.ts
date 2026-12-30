// A message as the model is given it: its text, and the images it came with.
import { fitImages } from "@earendil-works/pi-durable/images/fit";
import { createNodePhotonImages } from "@earendil-works/pi-durable/images/node";
import { type ImageProcessor, imageLimits } from "@earendil-works/pi-durable/tools";
import type { ImageContent, Models, TextContent } from "@earendil-works/pi-ai";
import type { TurnRequest } from "./types.ts";
import { messageOf } from "./util.ts";

// IMAGE_CAP bounds each image a message gives the model, whatever more the model would take: it is kept in the
// conversation, and its log, and is sent again with later requests as the rest of the conversation is.
const IMAGE_CAP = { maxWidth: 2000, maxHeight: 2000, maxBytes: 1.5 * 1024 * 1024 };

let processor: Promise<ImageProcessor> | undefined;

// inputOf is a message as the model is given it: its text, and the images it came with, each decoded and fitted to
// the model's limits and IMAGE_CAP. One that can't be is left out, and the model is told. A model without image input
// is shown a placeholder for each, by pi-durable, so a vision model the agent changes to sees them.
export async function inputOf(req: Pick<TurnRequest, "text" | "images">, use: TurnRequest["model"], models: Models): Promise<string | (TextContent | ImageContent)[]> {
	if (!req.images?.length) return req.text;
	const model = models.getModel(use.provider, use.model);
	const limits = imageLimits(model);
	const capped = {
		maxWidth: Math.min(limits.maxWidth, IMAGE_CAP.maxWidth),
		maxHeight: Math.min(limits.maxHeight, IMAGE_CAP.maxHeight),
		maxBytes: Math.min(limits.maxBytes, IMAGE_CAP.maxBytes),
	};
	const given: (TextContent | ImageContent)[] = [
		{ type: "text", text: req.text },
		...req.images.map((i): ImageContent => ({ type: "image", data: i.data, mimeType: i.mime_type })),
	];
	let images: ImageProcessor;
	try {
		images = await (processor ??= createNodePhotonImages());
	} catch (err) {
		processor = undefined;
		return `${req.text}\n\n[The images it came with could not be prepared: ${messageOf(err)}]`;
	}
	const fitted = await fitImages(given, capped, images);
	if (fitted.kind === "unchanged") return given;
	return fitted.notes.length ? [...fitted.content, { type: "text", text: fitted.notes.join("\n") }] : fitted.content;
}
