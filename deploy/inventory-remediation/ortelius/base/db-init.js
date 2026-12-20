// Ortelius database preparation for the demo (deploy/inventory-remediation, #1572). Idempotent.
// Runs in the ortelius-db-init Job with arangosh against database vulnmgt.
//
// 1. metadata/lazy_cve_edges {ready: true}: the backend builds cve2purl edges for packages that an
//    SBOM references after the OSV load only with LAZY_CVE_EDGES=true (set on the API by the render)
//    and this marker (Ortelius docs/implementation.md, "Lazy CVE edges"). It must exist before the
//    first SBOM is ingested. Safe on a fresh database: every CVE document is written by the pinned
//    loader, which stores affected[].base_purl.
// 2. OSV ecosystems marked as already loaded. The loader walks OSV's ecosystems.txt alphabetically
//    and serially and keeps a per-ecosystem high-water mark in metadata. Some feeds are huge and
//    irrelevant to the demo (Chainguard ~1.3 GB, Ubuntu ~0.9 GB, Wolfi, GIT, npm), and would delay
//    Maven by many hours. A mark set to "now" makes the loader take its incremental path for them
//    (only records modified afterwards). Marks are inserted only when absent, so a re-run never moves
//    a real mark. Remove one to load that ecosystem fully on the next run:
//      FOR m IN metadata FILTER m._key == "Ubuntu" AND m.demo_skipped == true REMOVE m IN metadata
const SKIPPED = ["Chainguard", "GIT", "Debian", "Linux", "CleanStart", "Docker Hardened Images", "Echo",
                 "Bitnami", "MinimOS", "Ubuntu", "Wolfi", "npm", "SUSE", "openSUSE", "openEuler", "TuxCare",
                 "Root", "Rocky Linux", "WordPress"];
if (!db._collection("metadata")) {
  // The backend creates its collections on first start; the Job retries until it has.
  throw new Error("collection metadata does not exist yet");
}
db._query("UPSERT {_key: 'lazy_cve_edges'} INSERT {_key: 'lazy_cve_edges', ready: true} UPDATE {ready: true} IN metadata");
const now = new Date().toISOString().replace(/\.[0-9]+Z$/, "Z");
const keys = SKIPPED.map(name => name.replace(/ /g, "-").replace(/[\[\]()]/g, ""));
keys.forEach(key => db._query(
  "UPSERT {_key: @k} INSERT {_key: @k, last_modified: @t, type: 'ecosystem_metadata', demo_skipped: true} UPDATE {} IN metadata",
  {k: key, t: now}));
print("lazy_cve_edges ready: " + db.metadata.document("lazy_cve_edges").ready);
print("skipped ecosystems marked: " + db._query(
  "FOR m IN metadata FILTER m._key IN @keys AND m.demo_skipped == true RETURN m._key", {keys: keys}).toArray().length);
