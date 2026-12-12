# Third-Party Licenses and Trademark Notices

Context Drop is licensed under the MIT License (see [LICENSE](LICENSE)). The repository also bundles third-party fonts and icons that are subject to their own licenses and trademark rights.

## Fonts

### Geist and Geist Mono
- Files: `cli/internal/orgserver/web/fonts/geist.woff2`, `cli/internal/orgserver/web/fonts/geist-mono.woff2`
- Copyright (c) 2023 Vercel, Inc. and basement.studio
- License: SIL Open Font License 1.1 (full text in [`cli/internal/orgserver/web/fonts/geist-OFL.txt`](cli/internal/orgserver/web/fonts/geist-OFL.txt))

## Icons and Brand Marks

### Lobe Icons (`@lobehub/icons`)
- Used for: Claude, Codex, Muse Code, and Antigravity marks in `cli/internal/orgserver/web/index.html`, `cli/internal/orgserver/web/logos/`, and `cli/internal/cli/icons/`
- Copyright (c) LobeHub
- License: MIT License

```text
MIT License

Copyright (c) 2023 LobeHub

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

### Third-Party Trademarks
Product names, logos, and brand marks bundled in `cli/internal/orgserver/web/logos/`, `cli/internal/cli/icons/`, `cli/extensions/slack/icons/`, and inline SVG symbols (including Claude, OpenAI/Codex, OpenCode, Pi, Muse Code, Antigravity, Slack, Linear, GitHub, Google, tmux, herdr, Rex, Conductor, and T3 Code) are the trademarks or registered trademarks of their respective owners. They are included solely to identify supported tools and integrations and are not covered by the MIT License grant in `LICENSE`.

## Syntax highlighting

- `cli/internal/orgserver/web/mod-highlight.js` bundles the TypeScript lexer and Pierre Dark theme from `@pierre/highlights` 0.7.0, Copyright 2025 Pierre Computer Company.
- [Apache License 2.0](cli/internal/orgserver/highlight/LICENSE.md). The worker entry and rebuild instructions are in `cli/internal/orgserver/highlight/worker.mjs`.
