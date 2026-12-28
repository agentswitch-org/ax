// Node 22+, @agentswitch/sdk. Set AX_URL and a read-only AX_TOKEN privately.
// Uses the authenticated gateway inventory (including visible peers), not UI state.
import { createSessionClient, SessionError } from "@agentswitch/sdk";

const ax = createSessionClient({ baseURL: process.env.AX_URL, token: process.env.AX_TOKEN });
const signal = AbortSignal.timeout(30000);
try {
  const { query } = await ax.contract({ signal });
  if (query?.language !== "axql") throw new Error("AXQL not advertised");
  const schema = await ax.querySchema({ signal });
  const fields = schema.entities.find(e => e.name === "sessions")?.fields ?? [];
  if (!["location_id", "preferred_location_id"].every(name => fields.some(f => f.name === name))) {
    throw new Error("Session Location fields unavailable");
  }
  const { hosts } = await ax.hosts({ signal });
  const { locations } = await ax.locations({ signal });
  const byQueryKey = new Map();
  for (const location of locations ?? []) {
    const key = location.axql_key;
    if (key) byQueryKey.set(key, byQueryKey.has(key) ? null : location);
  }
  const statement = `
    WITH active AS (
      SELECT id, coalesce(preferred_location_id, location_id) AS display_id
      FROM sessions WHERE live
    )
    SELECT display_id FROM active ORDER BY id`;
  let live = 0, matched = 0;
  for await (const page of ax.queryPages(statement, { pageSize: 50, signal })) {
    for (const [displayKey] of page.rows) {
      live++;
      // Display join only. Never send an AXQL ID to an action endpoint.
      const location = byQueryKey.get(displayKey);
      if (location?.live) matched++;
    }
  }
  // No identifiers, paths, raw response bodies or credentials in the report.
  console.log(JSON.stringify({ hosts: hosts.length, locations: locations?.length ?? 0, live, matched }));
} catch (err) {
  console.error(err instanceof SessionError ? err.code : "Inventory unavailable");
  process.exitCode = 1;
}
