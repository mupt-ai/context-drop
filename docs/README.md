# Context Drop docs

A standalone [Mintlify](https://mintlify.com/) site, laid out like `self-bench/docs`. Needs Node.js 22 or 24 (Mintlify does not support 25 and later).

```bash
cd docs
npm ci
npm run dev        # preview at localhost:3000
npm run validate   # build check and broken links, as CI runs it
```

To publish, connect `mupt-ai/context-drop` to a Mintlify project with **docs** as its documentation directory, and point `docs.contextdrop.dev` at it.
