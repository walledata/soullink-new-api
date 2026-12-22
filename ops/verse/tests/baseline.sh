#!/usr/bin/env bash
set -euo pipefail
previous=bde9b2f44887d34ec54799ae191d50f97914359e
official=0143253591179419b6a1a374ee8e350018dd6c66
target=${1:-HEAD}
git merge-base --is-ancestor "$official" "$target"
echo 'Existing upstream files changed by the fork'
git diff --name-status --no-renames --diff-filter=MDT "$official" "$target"
while IFS= read -r path; do
    case "$path" in
        router/relay-router.go|web/src/features/channels/index.tsx) ;;
        *) echo "::warning::Review additional upstream change to $path" ;;
    esac
done < <(git diff --name-only --no-renames --diff-filter=MDT "$official" "$target")
echo 'Changes including rename detection'
git diff --name-status --find-renames --diff-filter=MDRT "$official" "$target"
echo 'Added files'
git diff --name-only --no-renames --diff-filter=A "$official" "$target"
echo 'Dependency changes between the two upstream releases'
git diff --name-status "$previous" "$official" -- \
  router/relay-router.go middleware/{auth,distributor,gzip,access_token_routes}.go \
  service/{channel_select,group,billing,billing_session,token_counter}.go \
  controller/option.go model/{option,model_pricing_config,channel_satisfy,log,log_other,main}.go relay/common/relay_info.go \
  relay/helper/price.go web/src/lib/{http-client,auth-session}.ts \
  web/src/features/channels/{index.tsx,lib/channel-actions.ts} web/src/i18n/locales \
  .github/workflows
