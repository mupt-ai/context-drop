FROM node:24-slim AS worker
WORKDIR /app/hires-worker
COPY hires-worker/package*.json ./
RUN npm ci --omit=dev --ignore-scripts --no-audit --no-fund
COPY hires-worker/src ./src
ENV NODE_ENV=production
USER node
EXPOSE 8080
CMD ["node", "src/server.ts"]

FROM worker AS managed
USER root
COPY hires-sandbox/package*.json ../hires-sandbox/
RUN npm ci --prefix ../hires-sandbox --omit=dev --ignore-scripts --no-audit --no-fund
COPY hires-sandbox/src ../hires-sandbox/src
COPY hires-sandbox/register.ts ../hires-sandbox/
USER node
CMD ["node", "--import", "../hires-sandbox/register.ts", "src/server.ts"]
