// Keeps the web viewer's and the desktop app's translation catalogs in step
// with the source: the counterpart of go/scripts/l10ncheck for TypeScript.
//
// A message the web viewer or the desktop app shows a person is the string
// literal passed to t, tf, tn, tc or tfc from web/src/l10n, or to t, tf or tn
// from desktop/electron/l10n.ts, the desktop main process's loader of the
// same catalogs. This script reads web/src, desktop/src and desktop/electron
// (tests excluded), collects every such call, and compares the result with
// web/src/l10n/catalogs:
// source.json lists every message and the files that use it, and each other
// file is one language's translations of exactly those messages, in the
// format go/internal/l10n/catalogs uses.
//
// Usage, from the repository root:
//
//	npm --prefix web run l10n                 fail if anything is out of step
//	npm --prefix web run l10n -- --update     rewrite the catalogs
//
// --update rewrites source.json, adds each new message to every language
// with an empty translation, and removes messages the source no longer has.
// The check then fails until the empty translations are filled in.
//
// In either mode it also reports:
//
//   - a message that is not a string literal (a variable, or a template
//     literal with expressions), which no catalog can hold;
//   - one of the functions used other than by calling it, imported other
//     than by name, or re-exported, which would hide calls from this check;
//   - a message that is counted in one place (tn) and plain in another, or
//     counted with two different plurals;
//   - a tf, tfc or tn call whose arguments do not match its format, or whose
//     format uses a directive the web viewer does not format.
//
// The check also fails on an empty translation, a translation whose
// placeholders or surrounding spaces differ from the English, one with a "?"
// the English does not have or a U+FFFD (letters an encoding lost), plural
// forms the language never uses or lacks, a catalog the desktop main process does
// not import (it cannot list the directory as Vite does), and a file not in
// the canonical layout (Python's json.dumps(..., ensure_ascii=False,
// indent=2, sort_keys=True) and a newline, which go/scripts/l10ncheck and
// its merge driver write too).

import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import ts from 'typescript';
import { argumentCount, directives, unsupportedDirectives } from '../src/l10n/format.ts';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..');
const l10nModule = path.join(root, 'web', 'src', 'l10n');
/** The desktop main process's l10n module, which bundles each catalog by name. */
const mainProcessModule = path.join(root, 'desktop', 'electron', 'l10n');
const catalogDir = 'web/src/l10n/catalogs';
const sourceFile = 'source.json';
const contextSeparator = '\u0004';
const functions = new Set(['t', 'tf', 'tn', 'tc', 'tfc']);
const pluralCategories = ['zero', 'one', 'two', 'few', 'many', 'other'];

const scanned = [
  { directory: 'web/src', extensions: ['.ts', '.tsx'] },
  { directory: 'desktop/src', extensions: ['.ts', '.tsx'] },
  { directory: 'desktop/electron', extensions: ['.ts'] },
];

function main() {
  const flags = process.argv.slice(2);
  const update = flags.includes('--update');
  if (flags.some(flag => flag !== '--update')) {
    console.error('usage: l10ncheck.mjs [--update]');
    process.exit(2);
  }
  const collector = collect(sourceFiles());
  for (const [key, entry] of collector.entries) {
    if (entry.counted && entry.plain) {
      collector.problems.add(`${describe(key)} is both a counted message and a plain one; give the two uses different text`);
    }
  }
  const { differences, translations } = reconcile(collector.entries, update);
  // By file, then by line as a number.
  const byPosition = new Intl.Collator('en', { numeric: true }).compare;
  const findings = [...[...collector.problems].sort(byPosition), ...mainProcessCatalogs(), ...differences, ...translations];
  for (const finding of findings) console.log(finding);
  if (differences.length > 0) console.log('run `npm --prefix web run l10n -- --update` and translate the new messages');
  if (findings.length > 0) process.exit(1);
}

/** The files to read: the source of both apps, without tests and without the l10n module itself. */
function sourceFiles() {
  const files = [];
  for (const { directory, extensions } of scanned) {
    const absolute = path.join(root, directory);
    if (!fs.existsSync(absolute)) continue;
    for (const name of fs.readdirSync(absolute, { recursive: true })) {
      const file = path.join(absolute, name);
      const relative = repositoryPath(file);
      if (!extensions.includes(path.extname(file)) || file.endsWith('.d.ts')) continue;
      if (relative.split('/').includes('__tests__') || /\.(test|spec)\.tsx?$/.test(file)) continue;
      if (relative === 'web/src/test-utils.ts' || relative === 'web/src/test-setup.ts') continue;
      if (file.startsWith(l10nModule + path.sep) || file === `${mainProcessModule}.ts`) continue;
      files.push(file);
    }
  }
  return files.sort();
}

function repositoryPath(file) {
  return path.relative(root, file).split(path.sep).join('/');
}

/**
 * Whether an import specifier names web/src/l10n, through the `@` alias both
 * apps define or a relative path, or the main process's desktop/electron/l10n.ts.
 */
function namesL10n(specifier, fromFile) {
  let target;
  if (specifier.startsWith('@/')) target = path.join(root, 'web', 'src', specifier.slice(2));
  else if (specifier.startsWith('.')) target = path.resolve(path.dirname(fromFile), specifier);
  else return false;
  target = target.replace(/\.(tsx?|jsx?|mjs)$/, '').replace(/[\\/]index$/, '');
  return target === l10nModule || target === mainProcessModule;
}

/** The catalogs desktop/electron/l10n.ts does not import, whose language its menus would draw in English. */
function mainProcessCatalogs() {
  const file = `${mainProcessModule}.ts`;
  if (!fs.existsSync(file)) return [];
  const text = fs.readFileSync(file, 'utf8');
  return fs
    .readdirSync(path.join(root, ...catalogDir.split('/')))
    .filter(name => name.endsWith('.json') && name !== sourceFile)
    .sort()
    .filter(name => !text.includes(`/l10n/catalogs/${name}'`))
    .map(name => `${repositoryPath(file)}: import ${catalogDir}/${name} into CATALOGS, or the main process shows that language in English`);
}

function collect(files) {
  // Only names are resolved, so nothing beyond the files themselves is read.
  const program = ts.createProgram(files, {
    noResolve: true,
    noLib: true,
    types: [],
    jsx: ts.JsxEmit.ReactJSX,
    target: ts.ScriptTarget.ES2022,
  });
  const checker = program.getTypeChecker();
  const entries = new Map();
  const problems = new Set();
  const wanted = new Set(files);
  for (const source of program.getSourceFiles()) {
    if (!wanted.has(path.normalize(source.fileName))) continue;
    collectFile(source, checker, entries, problems);
    if (drawnDirectories.some(directory => repositoryPath(source.fileName).startsWith(`${directory}/`))) {
      collectUntranslated(source, problems);
    }
  }
  return { entries, problems };
}

/* -------------------------------------------------------------------------- */
/* Forgotten text                                                             */
/* -------------------------------------------------------------------------- */

/** The directories whose JSX is checked for text nobody marked for translation. */
const drawnDirectories = ['web/src', 'desktop/src'];

/** The JSX attributes whose value a person reads (or hears, for aria-label). */
const drawnAttributes = new Set(['aria-label', 'title', 'placeholder', 'alt', 'label']);

// The comment that excuses the text on its line: `// l10n-ignore: <why>`, or a
// block comment of the same words inside braces among JSX children.
const optOut = /\/[/*]\s*l10n-ignore:(.*?)(?:\*\/|$)/;

/** A key or a chord as the interface names it, which stays as it is in every language ("Enter", "q", "Ctrl+K"). */
const keyName =
  /^(?:(?:ctrl|alt|shift|cmd|meta|super|mod)[+-])*(?:enter|esc|escape|tab|space|backspace|delete|del|insert|home|end|pgup|pgdn|pageup|pagedown|up|down|left|right|f\d{1,2}|\S)$/iu;

/**
 * Whether text is text a person reads. What is not: text with no letter
 * outside its format directives (a glyph, punctuation, "%s"), and a key name
 * alone (go/scripts/l10ncheck's rule).
 */
function readable(text) {
  if (!/\p{L}/u.test(text.replace(/%(\[\d+\])?[-+# 0]*(\*|\d+)?(\.(\*|\d+))?(\[\d+\])?[a-zA-Z%]/g, ''))) return false;
  return !keyName.test(text.trim());
}

/**
 * Reports text drawn as it is written: JSX text, and the string literals of
 * the attributes a person reads or of a JSX child expression, including each
 * branch of a conditional and the fallback of `||` and `??`.
 */
function collectUntranslated(source, problems) {
  const file = repositoryPath(source.fileName);
  const lines = source.text.split('\n');
  const used = new Set();
  const lineOf = position => source.getLineAndCharacterOfPosition(position).line;

  const report = (position, text, where) => {
    const line = lineOf(position);
    if (optOut.test(lines[line])) {
      used.add(line);
      return;
    }
    problems.add(`${file}:${line + 1}: ${where} ${JSON.stringify(text.trim())} is drawn untranslated; write it with t('…'), or end the line with // l10n-ignore: <why>`);
  };

  // The literal results of an expression drawn as text.
  const drawnResults = (expression, where) => {
    if (!expression) return;
    if (ts.isParenthesizedExpression(expression)) drawnResults(expression.expression, where);
    else if (ts.isConditionalExpression(expression)) {
      drawnResults(expression.whenTrue, where);
      drawnResults(expression.whenFalse, where);
    } else if (ts.isBinaryExpression(expression)) {
      const operator = expression.operatorToken.kind;
      if (operator === ts.SyntaxKind.BarBarToken || operator === ts.SyntaxKind.QuestionQuestionToken) {
        drawnResults(expression.left, where);
        drawnResults(expression.right, where);
      } else if (operator === ts.SyntaxKind.AmpersandAmpersandToken) drawnResults(expression.right, where);
    } else if (ts.isStringLiteral(expression) || ts.isNoSubstitutionTemplateLiteral(expression)) {
      if (readable(expression.text)) report(expression.getStart(source), expression.text, where);
    } else if (ts.isTemplateExpression(expression)) {
      const parts = [expression.head.text, ...expression.templateSpans.map(span => span.literal.text)];
      if (parts.some(readable)) report(expression.getStart(source), expression.getText(source), where);
    }
  };

  const visit = node => {
    if (ts.isJsxText(node) && !node.containsOnlyTriviaWhiteSpaces && readable(node.text)) {
      report(node.getStart(source) + node.text.search(/\S/), node.text, 'the JSX text');
    } else if (ts.isJsxAttribute(node) && drawnAttributes.has(node.name.getText(source))) {
      const where = `the ${node.name.getText(source)}`;
      const value = node.initializer;
      if (value && ts.isStringLiteral(value)) drawnResults(value, where);
      else if (value && ts.isJsxExpression(value)) drawnResults(value.expression, where);
    } else if (ts.isJsxExpression(node) && (ts.isJsxElement(node.parent) || ts.isJsxFragment(node.parent))) {
      drawnResults(node.expression, 'the JSX child');
    }
    ts.forEachChild(node, visit);
  };
  visit(source);

  lines.forEach((text, line) => {
    const match = optOut.exec(text);
    if (!match) return;
    if (match[1].trim() === '') problems.add(`${file}:${line + 1}: l10n-ignore needs a reason after its colon`);
    if (!used.has(line)) problems.add(`${file}:${line + 1}: l10n-ignore excuses nothing on its line; remove it`);
  });
}

function collectFile(source, checker, entries, problems) {
  const file = repositoryPath(source.fileName);
  const at = node => `${file}:${source.getLineAndCharacterOfPosition(node.getStart(source)).line + 1}`;
  // The imported functions, by the symbol of their local name.
  const bindings = new Map();
  for (const statement of source.statements) {
    const specifier = statement.moduleSpecifier;
    if (!specifier || !ts.isStringLiteral(specifier) || !namesL10n(specifier.text, source.fileName)) continue;
    if (ts.isExportDeclaration(statement)) {
      problems.add(`${at(statement)}: re-export nothing from the l10n module; import t, tf, tn, tc and tfc where they are called`);
      continue;
    }
    const clause = ts.isImportDeclaration(statement) ? statement.importClause : undefined;
    if (!clause || clause.isTypeOnly) continue;
    if (clause.name || (clause.namedBindings && ts.isNamespaceImport(clause.namedBindings))) {
      problems.add(`${at(statement)}: import the l10n functions by name (import { t } from '@/l10n')`);
      continue;
    }
    for (const element of clause.namedBindings?.elements ?? []) {
      const imported = (element.propertyName ?? element.name).text;
      if (!element.isTypeOnly && functions.has(imported)) {
        bindings.set(checker.getSymbolAtLocation(element.name), imported);
      }
    }
  }
  if (bindings.size === 0) return;
  const localNames = new Set([...bindings.keys()].map(symbol => symbol.name));

  const entry = key => {
    let found = entries.get(key);
    if (!found) {
      found = { files: new Set(), counted: false, other: '', plain: false };
      entries.set(key, found);
    }
    found.files.add(file);
    return found;
  };

  const literal = (call, index, what) => {
    const argument = call.arguments[index];
    if (argument && (ts.isStringLiteral(argument) || ts.isNoSubstitutionTemplateLiteral(argument))) return argument.text;
    const name = call.expression.text;
    if (!argument) problems.add(`${at(call)}: ${name} needs its ${what}`);
    else if (ts.isTemplateExpression(argument)) {
      problems.add(`${at(argument)}: ${name} is given a template literal with expressions as its ${what}, so no catalog can hold it; pass a format to tf instead`);
    } else problems.add(`${at(argument)}: ${name} needs its ${what} as a string literal, so the catalogs can hold it`);
    return null;
  };

  const checkFormat = (call, format, consumed) => {
    for (const directive of unsupportedDirectives(format)) {
      problems.add(`${at(call)}: the format ${JSON.stringify(format)} uses ${directive}; the web viewer formats only %s, %d, %v, %% and %[n]s`);
    }
    if (call.arguments.slice(consumed).some(ts.isSpreadElement)) return;
    const want = argumentCount(format);
    const got = call.arguments.length - consumed;
    if (want !== got) {
      problems.add(`${at(call)}: the format ${JSON.stringify(format)} takes ${want} arguments and the call passes ${got}`);
    }
  };

  const contextOf = (call, context) => {
    if (context === '' || context.includes(contextSeparator)) {
      problems.add(`${at(call)}: the context ${JSON.stringify(context)} must be a nonempty name`);
      return false;
    }
    return true;
  };

  const call = (node, name) => {
    switch (name) {
      case 't': {
        const message = literal(node, 0, 'message');
        if (message !== null) entry(message).plain = true;
        if (node.arguments.length > 1) problems.add(`${at(node)}: t takes only its message; use tf to format arguments`);
        break;
      }
      case 'tc': {
        const context = literal(node, 0, 'context');
        const message = literal(node, 1, 'message');
        if (context !== null && message !== null && contextOf(node, context)) entry(context + contextSeparator + message).plain = true;
        if (node.arguments.length > 2) problems.add(`${at(node)}: tc takes only its context and message; use tfc to format arguments`);
        break;
      }
      case 'tf': {
        const format = literal(node, 0, 'format');
        if (format === null) break;
        entry(format).plain = true;
        checkFormat(node, format, 1);
        break;
      }
      case 'tfc': {
        const context = literal(node, 0, 'context');
        const format = literal(node, 1, 'format');
        if (context === null || format === null || !contextOf(node, context)) break;
        entry(context + contextSeparator + format).plain = true;
        checkFormat(node, format, 2);
        break;
      }
      case 'tn': {
        const one = literal(node, 1, 'singular');
        const other = literal(node, 2, 'plural');
        if (one === null || other === null) break;
        const found = entry(one);
        if (found.counted && found.other !== other) {
          problems.add(`${at(node)}: ${JSON.stringify(one)} is counted with the plural ${JSON.stringify(other)} here and ${JSON.stringify(found.other)} elsewhere`);
        }
        found.counted = true;
        found.other = other;
        checkFormat(node, one, 3);
        if (other !== one) checkFormat(node, other, 3);
        break;
      }
    }
  };

  const visit = node => {
    if (ts.isIdentifier(node) && localNames.has(node.text) && !isMemberName(node)) {
      const parent = node.parent;
      const symbol = ts.isShorthandPropertyAssignment(parent)
        ? checker.getShorthandAssignmentValueSymbol(parent)
        : checker.getSymbolAtLocation(node);
      const name = bindings.get(symbol);
      if (name && !ts.isImportSpecifier(parent)) {
        if (ts.isCallExpression(parent) && parent.expression === node) call(parent, name);
        else problems.add(`${at(node)}: ${name} is used other than by calling it, which hides its messages from this check`);
      }
    }
    ts.forEachChild(node, visit);
  };
  visit(source);
}

/** Whether an identifier names a member (`x.t`, `{ t: … }`) rather than a value in scope. */
function isMemberName(node) {
  const parent = node.parent;
  return (
    ((ts.isPropertyAccessExpression(parent) || ts.isQualifiedName(parent)) && parent.name === node) ||
    ((ts.isPropertyAssignment(parent) ||
      ts.isMethodDeclaration(parent) ||
      ts.isPropertyDeclaration(parent) ||
      ts.isPropertySignature(parent) ||
      ts.isMethodSignature(parent) ||
      ts.isGetAccessor(parent) ||
      ts.isSetAccessor(parent) ||
      ts.isJsxAttribute(parent)) &&
      parent.name === node)
  );
}

/* -------------------------------------------------------------------------- */
/* Catalogs                                                                   */
/* -------------------------------------------------------------------------- */

/**
 * Compares the catalogs with the collected messages, or with update rewrites
 * them. Returns what is out of step, which --update fixes, and what is wrong
 * with the translations, which a translator fixes.
 */
function reconcile(entries, update) {
  const directory = path.join(root, ...catalogDir.split('/'));
  const differences = [];
  const translations = [];

  const source = {};
  for (const [key, entry] of entries) {
    const described = { in: [...entry.files].sort(compareCodePoints) };
    if (entry.counted) described.other = entry.other;
    source[key] = described;
  }
  const sourceText = encode(nest(source));
  const sourcePath = path.join(directory, sourceFile);
  const existingSource = fs.existsSync(sourcePath) ? fs.readFileSync(sourcePath, 'utf8') : null;
  if (existingSource !== sourceText) {
    differences.push(`${catalogDir}/${sourceFile} does not match the messages in the source`);
    if (update) fs.writeFileSync(sourcePath, sourceText);
  }

  const names = fs
    .readdirSync(directory)
    .filter(name => name.endsWith('.json') && name !== sourceFile)
    .sort();
  for (const name of names) {
    const label = `${catalogDir}/${name}`;
    const existing = fs.readFileSync(path.join(directory, name), 'utf8');
    let file;
    try {
      file = JSON.parse(existing);
    } catch (error) {
      console.error(`${label}: ${error.message}`);
      process.exit(2);
    }
    const current = { ...(file.messages ?? {}) };
    for (const [context, messages] of Object.entries(file.contexts ?? {})) {
      for (const [message, value] of Object.entries(messages)) current[context + contextSeparator + message] = value;
    }
    const messages = {};
    const added = [];
    const removed = [];
    for (const [key, entry] of entries) {
      const value = current[key];
      const isForms = value !== null && typeof value === 'object' && !Array.isArray(value);
      const isText = typeof value === 'string';
      if (key in current && ((entry.counted && isForms) || (!entry.counted && isText))) messages[key] = value;
      else {
        messages[key] = entry.counted ? { other: '' } : '';
        added.push(key);
      }
    }
    for (const key of Object.keys(current)) {
      if (!entries.has(key)) removed.push(key);
    }
    const catalog = nest(messages);
    catalog.language = file.language;
    catalog.name = file.name;
    const rewritten = encode(catalog);

    if (`${file.language}.json` !== name || typeof file.name !== 'string' || file.name.trim() === '') {
      console.error(`${label} must hold the language ${JSON.stringify(name.slice(0, -'.json'.length))} and its name`);
      process.exit(2);
    }
    if (rewritten !== existing) {
      added.sort(compareCodePoints);
      removed.sort(compareCodePoints);
      for (const key of added) differences.push(`${label}: lacks ${describe(key)}`);
      for (const key of removed) differences.push(`${label}: has ${describe(key)}, which the source no longer has`);
      if (added.length + removed.length === 0) differences.push(`${label} is not in the canonical layout`);
      if (update) fs.writeFileSync(path.join(directory, name), rewritten);
    }
    if (update) {
      const untranslated = translationProblems(label, file.language, messages, entries, new Set());
      if (untranslated.length > 0) console.log(`${label}: ${untranslated.length} translations to write or correct`);
    } else {
      // A message the catalog lacks is reported once, as lacking.
      translations.push(...translationProblems(label, file.language, messages, entries, new Set(added)));
    }
  }
  return update ? { differences: [], translations: [] } : { differences, translations };
}

/**
 * What is wrong with a language's translations of the source's messages
 * (go/internal/l10n's TestEveryCatalogTranslatesEveryMessageOfTheSource).
 */
function translationProblems(label, language, messages, entries, skipped) {
  const problems = [];
  let rules;
  try {
    rules = new Intl.PluralRules(language);
  } catch {
    return [`${label}: ${JSON.stringify(language)} is not a language tag`];
  }
  // The categories whole numbers take in this language. A counted message
  // needs each of the ordinary ones; `many` in French, Spanish and Portuguese
  // is only for millions and may be left to `other`.
  const needed = new Set();
  for (let n = 0; n < 200; n++) needed.add(rules.select(n));
  const allowed = new Set([...needed, rules.select(1_000_000), rules.select(2_000_000)]);

  const check = (key, english, translated) => {
    if (translated.trim() === '') {
      problems.push(`${label}: ${describe(key)} is not translated`);
      return;
    }
    const want = directives(english).join(' ');
    const got = directives(translated).join(' ');
    if (want !== got) {
      problems.push(`${label}: ${describe(key)} formats [${want}] but its translation ${JSON.stringify(translated)} formats [${got}]`);
    }
    const [wantStart, wantEnd] = edges(english);
    const [gotStart, gotEnd] = edges(translated);
    if (wantStart !== gotStart || wantEnd !== gotEnd) {
      problems.push(`${label}: ${describe(key)} and its translation ${JSON.stringify(translated)} do not start and end with the same spaces`);
    }
    // Hard-won: #2567: an encoding that lost accented letters left "?" in their place.
    if (translated.split('?').length > english.split('?').length || translated.includes('\uFFFD')) {
      problems.push(`${label}: the translation ${JSON.stringify(translated)} of ${describe(key)} has a "?" the English does not, or U+FFFD: characters were lost`);
    }
  };

  for (const [key, entry] of entries) {
    if (skipped.has(key)) continue;
    const value = messages[key];
    const english = key.includes(contextSeparator) ? key.slice(key.indexOf(contextSeparator) + 1) : key;
    if (!entry.counted) {
      if (typeof value === 'string') check(key, english, value);
      continue;
    }
    if (value === null || typeof value !== 'object') continue;
    for (const [category, translated] of Object.entries(value)) {
      if (!pluralCategories.includes(category)) {
        problems.push(`${label}: ${describe(key)} has the unknown plural category ${JSON.stringify(category)}`);
      } else if (typeof translated !== 'string') {
        problems.push(`${label}: the ${JSON.stringify(category)} form of ${describe(key)} is not text`);
      } else if (translated !== '' && !allowed.has(category)) {
        problems.push(`${label}: ${describe(key)} has a ${JSON.stringify(category)} form, which the language never uses`);
      } else if (translated !== '') {
        check(key, entry.other, translated);
      }
    }
    for (const category of needed) {
      if (typeof value[category] !== 'string' || value[category] === '') {
        problems.push(`${label}: ${describe(key)} lacks its ${JSON.stringify(category)} form`);
      }
    }
  }
  return problems;
}

/** The whitespace a message starts and ends with, which layout around it relies on. */
function edges(message) {
  const start = message.match(/^[ \n]*/)[0];
  const end = message.slice(start.length).match(/[ \n]*$/)[0];
  return [start, end];
}

/** The file form of a set of entries: plain messages under "messages", messages used in a context under "contexts". */
function nest(entries) {
  const messages = {};
  const contexts = {};
  for (const [key, value] of Object.entries(entries)) {
    const split = key.indexOf(contextSeparator);
    if (split < 0) {
      messages[key] = value;
      continue;
    }
    const context = key.slice(0, split);
    contexts[context] ??= {};
    contexts[context][key.slice(split + 1)] = value;
  }
  return { messages, contexts };
}

/** Names a catalog key for a person. */
function describe(key) {
  const split = key.indexOf(contextSeparator);
  if (split < 0) return JSON.stringify(key);
  return `${JSON.stringify(key.slice(split + 1))} in the context ${JSON.stringify(key.slice(0, split))}`;
}

/** Orders strings by code point, as Go and Python sort keys (JavaScript's default compares UTF-16 units). */
function compareCodePoints(a, b) {
  const left = [...a];
  const right = [...b];
  for (let i = 0; i < Math.min(left.length, right.length); i++) {
    const difference = left[i].codePointAt(0) - right[i].codePointAt(0);
    if (difference !== 0) return difference;
  }
  return left.length - right.length;
}

/**
 * The one layout of a catalog file: keys sorted, two-space indentation, text
 * written as it is rather than escaped, and a final newline. A plain
 * JSON.stringify would put keys that look like array indexes first.
 */
function encode(value) {
  return `${encodeValue(value, '')}\n`;
}

function encodeValue(value, indent) {
  if (value === null || typeof value !== 'object') return JSON.stringify(value);
  const inner = `${indent}  `;
  if (Array.isArray(value)) {
    if (value.length === 0) return '[]';
    return `[\n${value.map(item => inner + encodeValue(item, inner)).join(',\n')}\n${indent}]`;
  }
  const keys = Object.keys(value).sort(compareCodePoints);
  if (keys.length === 0) return '{}';
  return `{\n${keys.map(key => `${inner}${JSON.stringify(key)}: ${encodeValue(value[key], inner)}`).join(',\n')}\n${indent}}`;
}

main();
