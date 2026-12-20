# The isolation matrix on real VMs (matrix.mjs). Run through Compose's
# "matrix" profile: scripts/lab-remote.sh matrix.
FROM node:25-alpine
WORKDIR /app
COPY package*.json ./
RUN npm ci --omit=dev --ignore-scripts --no-audit --no-fund && npm cache clean --force
COPY matrix.mjs ./
USER node
CMD ["node", "matrix.mjs"]
