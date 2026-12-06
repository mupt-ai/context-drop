FROM node:24-slim
WORKDIR /app
# What the packages depend on is exactly what package-lock.json has, checksums included, and no
# package's install script is run.
COPY package.json package-lock.json ./
RUN npm ci --omit=dev --ignore-scripts --no-audit --no-fund
COPY src ./src
# A chief's files here are only a copy of its log in the org server's database, so they go with the
# instance. /tmp is where Cloud Run has room.
ENV CHIEF_WORKER_DIR=/tmp/chief-worker NODE_ENV=production
USER node
EXPOSE 8080
CMD ["node", "src/server.mjs"]
