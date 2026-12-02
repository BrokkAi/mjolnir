#!/usr/bin/env node

import { execFileSync } from "node:child_process";
import { readFile, readdir, writeFile } from "node:fs/promises";
import path from "node:path";
import { fileURLToPath } from "node:url";

const repositoryRoot = path.resolve(
  path.dirname(fileURLToPath(import.meta.url)),
  "..",
);
if (!process.argv[2]) {
  throw new Error("usage: node scripts/generate-supplemental-third-party-notices.mjs OUTPUT");
}
const outputPath = path.resolve(repositoryRoot, process.argv[2]);

// cargo-about handles license files declared by Cargo packages. This inventory
// catches standalone notices, native payloads, and embedded assets that can
// otherwise change without anyone deciding whether an artifact notice is due.
const auditedStandaloneNotices = new Set(["cfg_aliases/NOTICES.md"]);
const auditedLinksPackages = new Set([
  // aws-lc-sys compiles the vendored AWS-LC source. Its nested LICENSE is
  // byte-identical to the package LICENSE apart from trailing whitespace, so
  // cargo-about already ships the complete Apache-2.0/ISC attribution. The
  // safe Rust wrapper links that native library without another payload.
  "aws-lc-rs",
  "aws-lc-sys",
  // Desktop system-library bindings and objc2's compiled helper are covered
  // by their Cargo package licenses; they do not embed separate payloads.
  "atk-sys",
  "gdk-sys",
  "gtk-sys",
  "objc2-exception-helper",
  "webkit2gtk-sys",
  "alsa-sys",
  "libmimalloc-sys",
  // The jemalloc C allocator has a separate BSD license, included below.
  "tikv-jemalloc-sys",
  "libsqlite3-sys",
  "prettyplease",
  // rayon-core uses `links` only to prevent multiple versions; its build
  // script does not link or ship a native library.
  "rayon-core",
  "ring",
  // Dynamic ORT payloads are pinned downloads with their own cached notices.
  "ort-sys",
  // The tokenizer statically links Oniguruma; its BSD notice is below.
  "onig_sys",
  // rusqlite selects sqlite-wasm-rs only for wasm32-unknown-unknown. Official
  // Mjolnir archives target native platforms, so its compiled SQLite payload
  // is not present in any release artifact.
  "sqlite-wasm-rs",
  // tree-sitter compiles its MIT-licensed C runtime from the Cargo package;
  // tree-sitter-language uses `links` only to enforce one language ABI and
  // emits wasm source metadata without linking another native payload.
  "tree-sitter",
  "tree-sitter-language",
  "wasm-bindgen-shared",
  // Vendored zstd has its own BSD-3-Clause license, included below.
  "zstd-sys",
]);
// The web UI is compiled from web/ into mj-server/src/web/dist, which the
// mj-server crate embeds in the binary.
const webRoot = path.join(repositoryRoot, "web");
const webDist = path.join(repositoryRoot, "mj-server", "src", "web", "dist");
const auditedFonts = new Set(["jetbrains-mono.woff2"]);
const fontExtensions = new Set([".eot", ".otf", ".ttf", ".woff", ".woff2"]);
// Rollup may bundle any package in the production closure of
// web/package-lock.json into the web UI. Every one of them must carry a
// license reviewed for redistribution in the binary.
const auditedWebLicenses = new Set(["ISC", "MIT"]);
// Development packages whose own code the build emits into the bundle. The
// Vite and Rollup license files also cover the packages they bundle, such as
// @rollup/plugin-commonjs, whose interop helper reaches the output.
const auditedWebBuildOutputs = [
  {
    name: "tailwindcss",
    licenseFile: "LICENSE",
    scope: "generates the web UI stylesheet embedded in the Mjolnir binary",
  },
  {
    name: "vite",
    licenseFile: "LICENSE.md",
    scope: "emits its module-preload and CommonJS interop helpers into the web UI embedded in the Mjolnir binary",
  },
  {
    name: "rollup",
    licenseFile: "LICENSE.md",
    scope: "emits its module namespace helpers into the web UI embedded in the Mjolnir binary",
  },
];

function cargoMetadata() {
  return JSON.parse(
    execFileSync(
      "cargo",
      ["metadata", "--locked", "--offline", "--format-version", "1"],
      {
        cwd: repositoryRoot,
        encoding: "utf8",
        maxBuffer: 32 * 1024 * 1024,
      },
    ),
  );
}

function resolvedPackageIds(metadata) {
  return new Set(metadata.resolve.nodes.map(({ id }) => id));
}

function resolvedPackage(metadata, name, version) {
  const resolvedIds = resolvedPackageIds(metadata);
  const matches = metadata.packages.filter(
    (packageInfo) =>
      packageInfo.name === name &&
      (!version || packageInfo.version === version) &&
      resolvedIds.has(packageInfo.id),
  );
  if (matches.length !== 1) {
    throw new Error(
      `expected exactly one resolved ${name}${version ? `@${version}` : ""} package, found ${matches.length}`,
    );
  }
  return matches[0];
}

function checkNativePackageInventory(metadata) {
  const resolvedIds = resolvedPackageIds(metadata);
  const unknown = metadata.packages
    .filter(
      (packageInfo) =>
        resolvedIds.has(packageInfo.id) &&
        packageInfo.links &&
        !auditedLinksPackages.has(packageInfo.name),
    )
    .map(({ name, version, links }) => `${name}@${version} (links=${links})`)
    .sort();
  if (unknown.length > 0) {
    throw new Error(
      `unaudited native-linking packages in the locked graph:\n${unknown.join("\n")}`,
    );
  }
}

async function checkStandaloneNoticeInventory(metadata) {
  const resolvedIds = resolvedPackageIds(metadata);
  const discovered = [];
  for (const packageInfo of metadata.packages) {
    if (!resolvedIds.has(packageInfo.id)) {
      continue;
    }
    const filenames = await readdir(packageRoot(packageInfo));
    for (const filename of filenames) {
      if (/^NOTICES?(?:\..*)?$/i.test(filename)) {
        discovered.push(`${packageInfo.name}/${filename}`);
      }
    }
  }
  const unknown = discovered
    .filter((notice) => !auditedStandaloneNotices.has(notice))
    .sort();
  if (unknown.length > 0) {
    throw new Error(
      `unaudited standalone notice files in the locked graph:\n${unknown.join("\n")}`,
    );
  }
}

async function checkFontInventory() {
  const discovered = (await readdir(webDist, { recursive: true }))
    .filter((relative) => fontExtensions.has(path.extname(relative).toLowerCase()))
    // Vite emits imported assets as assets/<source name>-<8-character content
    // hash><extension>; files copied from web/public keep their names.
    .map((relative) =>
      path.dirname(relative) === "assets"
        ? path.basename(relative).replace(/-[\w-]{8}(\.[^.]+)$/, "$1")
        : relative,
    )
    .sort();
  const expected = [...auditedFonts].sort();
  if (JSON.stringify(discovered) !== JSON.stringify(expected)) {
    throw new Error(
      `embedded font inventory changed:\nexpected ${expected.join(", ")}\nfound ${discovered.join(", ")}`,
    );
  }
}

function packageRoot(packageInfo) {
  return path.dirname(packageInfo.manifest_path);
}

function packageUrl(packageInfo) {
  return `https://crates.io/crates/${packageInfo.name}/${encodeURIComponent(packageInfo.version)}`;
}

async function legalFile(metadata, name, version, relativePath, component, scope) {
  const packageInfo = resolvedPackage(metadata, name, version);
  const text = (
    await readFile(path.join(packageRoot(packageInfo), relativePath), "utf8")
  ).trimEnd();
  if (!text) {
    throw new Error(`${name}/${relativePath} is empty`);
  }
  return {
    component,
    source: `${packageUrl(packageInfo)} (${relativePath})`,
    scope,
    text,
  };
}

async function checkedInLegalFile(relativePath) {
  const text = (await readFile(path.join(repositoryRoot, relativePath), "utf8"))
    .trimEnd();
  if (!text) {
    throw new Error(`${relativePath} is empty`);
  }
  return relativePath;
}


async function sqliteNativePayload(metadata) {
  const packageInfo = resolvedPackage(metadata, "libsqlite3-sys");
  const amalgamation = await readFile(
    path.join(packageRoot(packageInfo), "sqlite3", "sqlite3.c"),
    "utf8",
  );
  const sqliteVersion = "3.54.1";
  if (!amalgamation.includes(`SQLite\n** version ${sqliteVersion}`)) {
    throw new Error(
      `libsqlite3-sys does not contain the audited SQLite ${sqliteVersion} amalgamation`,
    );
  }
  return {
    component: `SQLite ${sqliteVersion} amalgamation`,
    source: `${packageUrl(packageInfo)} (sqlite3/sqlite3.c)`,
    scope: "statically linked into Mjolnir by libsqlite3-sys with its bundled feature",
    text: [
      "SQLite is dedicated to the public domain.",
      "https://www.sqlite.org/copyright.html",
    ].join("\n"),
  };
}

async function embeddedFontsNotice() {
  await checkedInLegalFile("licenses/OFL-1.1.md");
  return {
    component: "Embedded web font",
    source: "web/src/assets/fonts/jetbrains-mono.woff2",
    scope: "embedded in the Mjolnir binary and served by the web UI",
    text: [
      "The following font software is licensed under the SIL Open Font License 1.1. The complete terms are in OFL-1.1.md.",
      "",
      "- JetBrains Mono: Copyright 2020 The JetBrains Mono Project Authors (https://github.com/JetBrains/JetBrainsMono)",
      "  https://github.com/JetBrains/JetBrainsMono",
    ].join("\n"),
  };
}

// Reads a web package from web/node_modules, which `npm ci` installs from the
// lockfile, so each license text is the one published with the locked version.
async function installedWebPackage(lockPath, entry) {
  const directory = path.join(webRoot, lockPath);
  let manifest;
  try {
    manifest = JSON.parse(await readFile(path.join(directory, "package.json"), "utf8"));
  } catch (error) {
    if (error.code === "ENOENT") {
      throw new Error(
        `web/${lockPath} is not installed; run \`npm ci --ignore-scripts\` in web/ first`,
      );
    }
    throw error;
  }
  if (manifest.version !== entry.version) {
    throw new Error(
      `web/${lockPath} is installed at ${manifest.version}, but web/package-lock.json locks ${entry.version}`,
    );
  }
  return {
    directory,
    name: entry.name ?? lockPath.slice(lockPath.lastIndexOf("node_modules/") + "node_modules/".length),
    version: entry.version,
  };
}

function webPackageNotice(installed, licenseFile, text, scope) {
  if (!text) {
    throw new Error(`web/node_modules/${installed.name}/${licenseFile} is empty`);
  }
  return {
    component: `${installed.name} ${installed.version} (npm)`,
    source: `https://www.npmjs.com/package/${installed.name}/v/${installed.version} (${licenseFile})`,
    scope,
    text,
  };
}

async function webPackageNotices() {
  const lock = JSON.parse(await readFile(path.join(webRoot, "package-lock.json"), "utf8"));
  const lockEntries = Object.entries(lock.packages).filter(([lockPath]) => lockPath);
  const production = lockEntries.filter(([, entry]) => !entry.dev);
  const unaudited = production
    .filter(([, entry]) => !auditedWebLicenses.has(entry.license))
    .map(([lockPath, entry]) => `${lockPath}@${entry.version} (${entry.license ?? "no license"})`);
  if (unaudited.length > 0) {
    throw new Error(`unaudited licenses in the web UI's production packages:\n${unaudited.join("\n")}`);
  }

  const notices = [];
  for (const [lockPath, entry] of production) {
    const installed = await installedWebPackage(lockPath, entry);
    const licenseFiles = (await readdir(installed.directory)).filter((filename) =>
      /^(?:licen[cs]e|copying)(?:[.-].*)?$/i.test(filename),
    );
    if (licenseFiles.length !== 1) {
      throw new Error(
        `expected one license file in web/${lockPath}, found ${licenseFiles.length}: ${licenseFiles.join(", ")}`,
      );
    }
    const [licenseFile] = licenseFiles;
    const text = (await readFile(path.join(installed.directory, licenseFile), "utf8")).trimEnd();
    notices.push(
      webPackageNotice(
        installed,
        licenseFile,
        text,
        "production dependency of the web UI bundled into the Mjolnir binary",
      ),
    );
  }

  for (const { name, licenseFile, scope } of auditedWebBuildOutputs) {
    const lockPath = `node_modules/${name}`;
    const entry = lock.packages[lockPath];
    if (!entry || !auditedWebLicenses.has(entry.license)) {
      throw new Error(`web/package-lock.json does not lock ${name} under an audited license`);
    }
    const installed = await installedWebPackage(lockPath, entry);
    const text = (await readFile(path.join(installed.directory, licenseFile), "utf8")).trimEnd();
    notices.push(webPackageNotice(installed, licenseFile, text, scope));
  }
  return notices;
}

function render(sections) {
  const lines = [
    "MJOLNIR SUPPLEMENTAL THIRD-PARTY NOTICES",
    "",
    "This file supplements THIRD_PARTY_LICENSES.html. Cargo package metadata",
    "does not enumerate standalone NOTICE files, the embedded web UI's fonts and",
    "npm packages, or every license in native source and prebuilt",
    "static-library payloads.",
    "",
    "The sections below are generated from Cargo.lock, exact installed crate",
    "sources, web/package-lock.json and its installed packages, and a reviewed",
    "inventory of the non-Cargo assets shipped by official Mjolnir archives.",
  ];

  for (const section of sections) {
    lines.push(
      "",
      "=".repeat(80),
      section.component,
      "=".repeat(80),
      "",
      `Source: ${section.source}`,
      `Inclusion: ${section.scope}`,
      "",
      section.text,
    );
  }
  return `${lines.join("\n")}\n`;
}

async function main() {
  const metadata = cargoMetadata();
  checkNativePackageInventory(metadata);
  await checkStandaloneNoticeInventory(metadata);
  await checkFontInventory();
  const sections = [
    await legalFile(
      metadata,
      "cfg_aliases",
      "0.2.1",
      "NOTICES.md",
      "cfg_aliases third-party attribution",
      "used while compiling target-specific dependency configuration",
    ),
    await legalFile(
      metadata,
      "libmimalloc-sys",
      "0.1.49",
      "c_src/mimalloc/v3/LICENSE",
      "mimalloc native allocator",
      "statically linked into the musl Linux Mjolnir worker",
    ),
    await legalFile(
      metadata,
      "tikv-jemalloc-sys",
      "0.7.1+5.3.1-0-g81034ce1f1373e37dc865038e1bc8eeecf559ce8",
      "jemalloc/COPYING",
      "jemalloc native allocator",
      "statically linked into the Linux Mjolnir CLI and daemon",
    ),
    await legalFile(
      metadata,
      "zstd-sys",
      "2.0.16+zstd.1.5.7",
      "zstd/LICENSE",
      "Zstandard native compression library",
      "statically linked for checkpoint archive compression",
    ),
    await legalFile(
      metadata,
      "onig_sys",
      "69.9.3",
      "oniguruma/COPYING",
      "Oniguruma tokenizer regular-expression engine",
      "statically linked into the Guardian tokenizer",
    ),
    {
      component: "Downloaded ONNX inference runtime",
      source: "mj-github-relevance/src/onnx_runtime/runtime.json (official ONNX Runtime GitHub and Microsoft NuGet artifacts)",
      scope: "downloaded, verified and atomically cached at first preparation; not bundled in release archives",
      text: [
        "ONNX Runtime 1.23.0 is MIT licensed. Its LICENSE and ThirdPartyNotices.txt accompany the verified native library in the Mjolnir data-directory cache.",
        "GPU-eligible Windows hosts additionally download Microsoft.ML.OnnxRuntime.DirectML 1.23.0 and Microsoft.AI.DirectML 1.15.4. Their LICENSE, ThirdPartyNotices.txt, DirectML-LICENSE.txt and DirectML-LICENSE-CODE.txt accompany the cached DLLs.",
        "Only the official URL, size and SHA-256 pinned in runtime.json are accepted. The ORT main library is never selected from the system or PATH. Linux CUDA uses administrator-installed CUDA 12 and cuDNN 9 dependencies.",
      ].join("\n"),
    },
    {
      component: "Patronus Wolf Defender Jev",
      source: "https://huggingface.co/patronus-studio/wolf-defender-jev/blob/8cd431a3b997cce58d67e3512257ded01258000f/LICENSE",
      scope: "the Guardian downloads the pinned model on demand",
      text: (await readFile(path.join(repositoryRoot, "licenses/native/PATRONUS_WOLF_DEFENDER_JEV_LICENSE.txt"), "utf8")).trimEnd(),
    },
    await sqliteNativePayload(metadata),
    await embeddedFontsNotice(),
    ...(await webPackageNotices()),
  ];
  await writeFile(outputPath, render(sections), "utf8");
  process.stdout.write(`Wrote supplemental notices to ${outputPath}\n`);
}

await main();
