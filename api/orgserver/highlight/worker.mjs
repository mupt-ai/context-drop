// Rebuild from this directory (no npm dependencies needed to build the server):
// npm install --no-save --ignore-scripts @pierre/highlights@0.7.0 esbuild@0.28.2
// ./node_modules/.bin/esbuild worker.mjs --bundle --minify --outfile=../web/console/mods/mod-highlight.js
/*! Generated from highlight/worker.mjs with @pierre/highlights 0.7.0, Copyright 2025 Pierre Computer Company, Apache-2.0. */
import { createHighlighter } from "@pierre/highlights/core";
import typescript from "@pierre/highlights/langs/typescript";
import { pierreDark } from "@pierre/highlights/themes";

self.onmessage = async ({ data }) => {
  const highlighter = await createHighlighter({ langs: [typescript], themes: [pierreDark] });
  const { tokens } = highlighter.codeToTokens(data, { lang: "ts", theme: pierreDark });
  self.postMessage(tokens);
  self.close();
};
