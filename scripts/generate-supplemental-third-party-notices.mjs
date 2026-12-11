#!/usr/bin/env node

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

// The Go notices generator (go/scripts/notices) ships the license files of the
// Go standard library and of every Go module linked into the binaries. This
// inventory covers what Go module metadata cannot see: the embedded web UI's
// fonts and npm packages, and what Mjolnir downloads at run time. A change to
// any of them fails here until someone decides whether a notice is due.
//
// The web UI is compiled from web/, and go/internal/server embeds the compiled
// copy in the binary. That copy is what a release ships, so it is what is
// inventoried.
const webRoot = path.join(repositoryRoot, "web");
const webDist = path.join(repositoryRoot, "go", "internal", "server", "data", "web", "dist");
const auditedFonts = new Set(["jetbrains-mono.woff2"]);
const fontExtensions = new Set([".eot", ".otf", ".ttf", ".woff", ".woff2"]);
// The Guardian downloads the ONNX Runtime this manifest pins.
const onnxRuntimeManifest = "go/internal/githubrelevance/data/onnx_runtime/runtime.json";
const auditedOnnxRuntime = "1.23.0";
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

async function checkedInLegalFile(relativePath) {
  const text = (await readFile(path.join(repositoryRoot, relativePath), "utf8"))
    .trimEnd();
  if (!text) {
    throw new Error(`${relativePath} is empty`);
  }
  return text;
}

async function onnxRuntimeNotice() {
  const { platforms } = JSON.parse(await readFile(path.join(repositoryRoot, onnxRuntimeManifest), "utf8"));
  for (const [target, platform] of Object.entries(platforms)) {
    const webgpu = target.endsWith("-webgpu");
    const version = webgpu ? "1.32.0" : auditedOnnxRuntime;
    if (platform.version !== version) throw new Error(`${target} has unaudited ONNX Runtime ${platform.version}`);
    if (webgpu && !platform.archives.some((archive) => archive.url.includes("onnxruntime") && archive.url.includes("1.32.0"))) throw new Error(`${target} lacks its audited ONNX Runtime 1.32.0 core`);
    const names = new Set(platform.archives.flatMap((archive) => archive.files.map((file) => file.name)));
    if (!["LICENSE", "ThirdPartyNotices.txt"].every((name) => names.has(name))) throw new Error(`${target} lacks core notices`);
    if (webgpu && (!platform.provider_library || !names.has(platform.provider_library) || !["webgpu-LICENSE", "webgpu-ThirdPartyNotices.txt"].every((name) => names.has(name)) || !platform.archives.some((archive) => /onnxruntime_ep_webgpu-0\.6\.0-.*\.whl$/.test(archive.url)))) throw new Error(`${target} lacks the audited WebGPU 0.6.0 plugin or notices`);
  }
  return {
    component: "Downloaded ONNX inference runtime",
    source: `${onnxRuntimeManifest} (official ONNX Runtime GitHub and Microsoft NuGet artifacts)`,
    scope: "downloaded, verified and atomically cached at first preparation; not bundled in release archives",
    text: [
      `ONNX Runtime ${auditedOnnxRuntime} is MIT licensed. Its LICENSE and ThirdPartyNotices.txt accompany the verified native library in the Mjolnir data-directory cache.`,
      `GPU-eligible Windows hosts additionally download Microsoft.ML.OnnxRuntime.DirectML ${auditedOnnxRuntime} and Microsoft.AI.DirectML 1.15.4. Their LICENSE, ThirdPartyNotices.txt, DirectML-LICENSE.txt and DirectML-LICENSE-CODE.txt accompany the cached DLLs.`,
      "Linux and macOS WebGPU hosts download ONNX Runtime 1.32.0 and onnxruntime-ep-webgpu 0.6.0; both packages’ LICENSE and ThirdPartyNotices.txt accompany the cached libraries under distinct names.",
      "Only the official URL, size and SHA-256 pinned in runtime.json are accepted. The ORT main library is never selected from the system or PATH.",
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
    "This file supplements THIRD_PARTY_GO_NOTICES.txt, which carries the license",
    "files of the Go standard library and of every Go module linked into the",
    "binaries. Go module metadata does not enumerate the embedded web UI's fonts",
    "and npm packages, or what Mjolnir downloads at run time.",
    "",
    "The sections below are generated from web/package-lock.json and its",
    "installed packages, and a reviewed inventory of the other assets official",
    "Mjolnir archives ship or download.",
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
  await checkFontInventory();
  const sections = [
    await onnxRuntimeNotice(),
    {
      component: "Patronus Wolf Defender Jev",
      source: "https://huggingface.co/patronus-studio/wolf-defender-jev/blob/8cd431a3b997cce58d67e3512257ded01258000f/LICENSE",
      scope: "the Guardian downloads the pinned model on demand",
      text: await checkedInLegalFile("licenses/native/PATRONUS_WOLF_DEFENDER_JEV_LICENSE.txt"),
    },
    await embeddedFontsNotice(),
    ...(await webPackageNotices()),
  ];
  await writeFile(outputPath, render(sections), "utf8");
  process.stdout.write(`Wrote supplemental notices to ${outputPath}\n`);
}

await main();
