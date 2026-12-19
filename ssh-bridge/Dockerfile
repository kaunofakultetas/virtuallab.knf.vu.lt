# The browser terminal's SSH client, alone in its own container (see index.mjs).
FROM node:25-alpine
WORKDIR /app
COPY package*.json ./
# Pure JavaScript: ssh2's optional native crypto build is skipped.
RUN npm ci --omit=dev --ignore-scripts && npm cache clean --force
COPY index.mjs ./
USER node
EXPOSE 2222
CMD ["node", "index.mjs"]
