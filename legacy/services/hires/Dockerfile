FROM node:24-slim AS worker
WORKDIR /app/hires
COPY services/hires/package*.json ./
RUN npm ci --omit=dev --omit=optional --ignore-scripts --no-audit --no-fund
COPY services/hires/src ./src
ENV NODE_ENV=production
USER node
EXPOSE 8080
CMD ["node", "src/server.ts"]

FROM worker AS managed
USER root
RUN npm ci --omit=dev --ignore-scripts --no-audit --no-fund
USER node
CMD ["node", "--import", "./src/sandbox/register.ts", "src/server.ts"]
