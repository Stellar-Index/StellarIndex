// The build's per-entity reads the API warms after each restart, shared with
// cmd/stellarindex-api (its test compares its own set to this file): the warm
// must ask the exact request the build will, or the build reads cold.
import set from './build-warm-set.json';

export const BUILD_WARM_SET: Readonly<typeof set> = set;

/** buildWarmPath fills a BUILD_WARM_SET template's `{name}` slots, each value URI-encoded. */
export function buildWarmPath(
  template: string,
  vars: Readonly<Record<string, string>>,
): string {
  return template.replace(/\{(\w+)\}/g, (_, name: string) => {
    const v = vars[name];
    if (v === undefined)
      throw new Error(`buildWarmPath: no value for {${name}} in ${template}`);
    return encodeURIComponent(v);
  });
}
