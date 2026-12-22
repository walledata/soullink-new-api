#!/bin/sh
# Run in a clean, temporary web/ build context after installing the locked dependencies.
set -eu
test -s ../VERSION
export VITE_REACT_APP_VERSION="$(cat ../VERSION)"
test -n "$VITE_REACT_APP_VERSION"
export DISABLE_ESLINT_PLUGIN=true

# rc.53 reads import.meta.env through a local alias. A single property define
# does not reach that alias. Supply only public production metadata.
config="./verse-build-$$.ts"
set -C
cat > "$config" <<'TS'
import { defineConfig } from '@rsbuild/core'
import upstream from './rsbuild.config'

export default defineConfig(async (context) => {
  const config = await upstream(context)
  const version = process.env.VITE_REACT_APP_VERSION
  if (!version || context.envMode !== 'production') throw new Error('Expected a versioned production build')
  const metadata = { VITE_REACT_APP_VERSION: version, PROD: true, DEV: false, MODE: 'production' }
  return {
    ...config,
    source: {
      ...config.source,
      define: { ...config.source?.define, 'import.meta.env': JSON.stringify(metadata) },
    },
  }
})
TS
trap 'rm -f "$config"' EXIT
bun run build --config "$config"
grep -Fq -- "$VITE_REACT_APP_VERSION" dist/static/js/index.*.js
