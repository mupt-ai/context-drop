#!/usr/bin/env bash
# Build the server image and deploy it to Cloud Run, the home of contextdrop.dev.
#
#   deploy/cloudrun/deploy.sh
#
# Publishing a release deploys it too (.github/workflows/deploy.yml), which builds the image itself and
# passes it in IMAGE; without IMAGE, this builds it with Cloud Build.
#
# State lives in Cloud SQL (Postgres), so servers come and go freely: a deploy starts new ones, and
# daemons reconnect within seconds. Secrets come from Secret Manager; Slack, Linear, and sign-in with
# GitHub or Google are on only when their client ID secrets exist.
set -euo pipefail

PROJECT=${PROJECT:-context-drop}
REGION=${REGION:-us-central1}
SERVICE=${SERVICE:-context-drop}
SQL=${SQL:-context-drop:us-central1:context-drop}
MAX=${MAX:-2} # each server holds up to 6 database connections; db-f1-micro allows 25, and a deploy runs old and new servers at once
here=$(cd "$(dirname "$0")" && pwd)
tag=$(git -C "$here" rev-parse --short HEAD)
image=${IMAGE:-}
if [ -z "$image" ]; then
	image="$REGION-docker.pkg.dev/$PROJECT/context-drop/server:$tag"
	gcloud builds submit --project "$PROJECT" --region "$REGION" --tag "$image" "$here/../../cli"
fi

secrets="CONTEXT_DROP_DATABASE_URL=context-drop-database-url:latest,CONTEXT_DROP_ADMIN_TOKEN=context-drop-admin-token:latest"
# has reports whether a secret exists. Any answer but "not found" stops the deploy, since leaving a
# secret out of --set-secrets would remove it from the service.
has() {
	local err
	if err=$(gcloud secrets describe "$1" --project "$PROJECT" --format='value(name)' 2>&1 >/dev/null); then
		return 0
	fi
	if [[ $err == *NOT_FOUND* ]]; then
		return 1
	fi
	echo "deploy: cannot tell whether secret $1 exists: $err" >&2
	exit 1
}
# The token key seals each org's Slack app and tokens; orgs make their own apps with `slack setup`.
if has context-drop-slack-key; then
	secrets+=",CONTEXT_DROP_TOKEN_KEY=context-drop-slack-key:latest"
fi
# The server's small OpenAI model: Slack's auto mode and agents' names. Without it, auto mode queues
# every message and machines name their own agents.
if has context-drop-openai-key; then
	secrets+=",OPENAI_API_KEY=context-drop-openai-key:latest"
fi
# A shared Slack app, for orgs that installed it before they could make their own.
if has context-drop-slack-client-id; then
	for s in client-id:CLIENT_ID client-secret:CLIENT_SECRET signing-secret:SIGNING_SECRET; do
		secrets+=",CONTEXT_DROP_SLACK_${s#*:}=context-drop-slack-${s%%:*}:latest"
	done
fi
if has context-drop-linear-client-id; then
	for s in client-id:CLIENT_ID client-secret:CLIENT_SECRET webhook-secret:WEBHOOK_SECRET; do
		secrets+=",CONTEXT_DROP_LINEAR_${s#*:}=context-drop-linear-${s%%:*}:latest"
	done
fi
# A model for the chiefs of staff of orgs that bring no key of their own. Without it, each org brings one.
if has context-drop-chief-key; then
	secrets+=",CONTEXT_DROP_CHIEF_KEY=context-drop-chief-key:latest"
fi
# An E2B account for chiefs' computers. Without it, a chief has one only with its org's own E2B key.
if has context-drop-e2b-key; then
	secrets+=",CONTEXT_DROP_E2B_KEY=context-drop-e2b-key:latest"
fi
# The OAuth apps people sign in to the dashboard with. With neither, machines join with invites.
for login in github google; do
	if has "context-drop-$login-client-id"; then
		for s in client-id:CLIENT_ID client-secret:CLIENT_SECRET; do
			secrets+=",CONTEXT_DROP_$(echo "$login" | tr a-z A-Z)_${s#*:}=context-drop-$login-${s%%:*}:latest"
		done
	fi
done

gcloud run deploy "$SERVICE" --project "$PROJECT" --region "$REGION" --image "$image" \
	--service-account "context-drop-server@$PROJECT.iam.gserviceaccount.com" \
	--add-cloudsql-instances "$SQL" \
	--allow-unauthenticated --port 8080 --cpu 1 --memory 1Gi --no-cpu-throttling \
	--min-instances 1 --max-instances "$MAX" --concurrency 1000 --timeout 3600 --session-affinity \
	--env-vars-file "$here/env.yaml" \
	--set-secrets "$secrets"
