// Interaction checks for the two entry fields on the inbox dialogs' Allow list
// tab (the sender allow list and the send allow list).
// Run: node tests/inbox-allow-tab-check.cjs
//
// The Go suite cannot see what the dialog does to its checkboxes when the tab is
// opened. This harness runs the real _onAllowTab handlers and editors from
// internal/httpapp/assets/app.js over a minimal DOM stand-in and asserts that:
//
//   - opening the tab never ticks or unticks a restriction: those checkboxes
//     are the inbox's saved settings and are posted on Save;
//   - the caret lands in the first open list, and in no list when both are off;
//   - every recipient-editor method app.js calls exists (a missing one throws
//     before the Add inbox dialog opens);
//   - the add dialog's send list posts the fields the create handler reads.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const root = fs.readFileSync('internal/httpapp/assets/app.js', 'utf8');

// closureAt returns the source of the top-level `(function () { ... })()` whose
// body contains marker, so each test can run one real closure on its own.
function closureAt(marker) {
  const at = root.indexOf(marker);
  assert.ok(at > 0, 'marker not found: ' + marker);
  const start = root.lastIndexOf('(function () {', at);
  assert.ok(start > 0, 'closure start not found: ' + marker);
  let depth = 0;
  for (let i = root.indexOf('{', start); i < root.length; i++) {
    if (root[i] === '{') { depth++; }
    if (root[i] === '}') {
      depth--;
      if (depth === 0) {
        return root.slice(start, i + 1);
      }
    }
  }
  throw new Error('unbalanced closure: ' + marker);
}

// expressionAt returns the source of one function expression (e.g. function
// initRecipientEditor(){...}), found by its opening braces.
function expressionAt(marker, from = 0) {
  const at = root.indexOf(marker, from);
  assert.ok(at >= 0, 'marker not found: ' + marker);
  const open = root.indexOf('{', at);
  let depth = 0;
  for (let i = open; i < root.length; i++) {
    if (root[i] === '{') { depth++; }
    if (root[i] === '}') {
      depth--;
      if (depth === 0) {
        return root.slice(at, i + 1);
      }
    }
  }
  throw new Error('unbalanced function: ' + marker);
}

// initSenderEditor is written as `var initSenderEditor = (function () {
// ... })();`. expressionAt stops at the IIFE's closing brace, so its source
// misses the final `)`: appending it leaves the factory, which is then called.
// The `)` is built with String.fromCharCode so this text never reads as a stray
// invocation.
function SenderFactory(document) {
  var src = expressionAt('var initSenderEditor = (function () {')
    .replace(new RegExp('^var initSenderEditor = '), '') + String.fromCharCode(41) + '();';
  return new Function('document', 'return ' + src)(document);
}

const INIT_RECIPIENT = expressionAt('function initRecipientEditor(');

class Element {
  constructor(tag = 'DIV') {
    this.tagName = tag;
    this.children = [];
    this.events = {};
    this.dataset = {};
    this.value = '';
    this.hidden = false;
    this.disabled = false;
    this.checked = false;
    this.type = '';
    this.textContent = '';
    this.className = '';
    this.focused = false;
  }
  addEventListener(name, fn) { (this.events[name] = this.events[name] || []).push(fn); }
  emit(name, event = {}) { (this.events[name] || []).slice().forEach(fn => fn(event)); }
  appendChild(child) { this.children.push(child); child.parentNode = this; return child; }
  remove() {
    if (this.parentNode) {
      this.parentNode.children = this.parentNode.children.filter(child => child !== this);
      this.parentNode = null;
    }
  }
  setAttribute() {}
  focus() { this.focused = true; }
  get nodes() {
    const out = [];
    const walk = node => node.children.forEach(child => {
      out.push(child);
      walk(child);
    });
    walk(this);
    return out;
  }
  querySelectorAll(selector) {
    const match = {
      'input[name=allowed_recipient]': child => child.name === 'allowed_recipient',
      'input[name=allowed]': child => child.name === 'allowed',
      '.empty': child => child.className === 'empty',
      '.locked': child => child.className === 'locked'
    }[selector];
    assert.ok(match, 'unsupported selector ' + selector);
    return this.nodes.filter(match);
  }
  querySelector(selector) { return this.querySelectorAll(selector)[0] || null; }
  set innerHTML(_) { this.children = []; }
}

function element(id) {
  const el = new Element('INPUT');
  el.id = id;
  return el;
}

// wireRecipientEditor builds one real initRecipientEditor instance over ids
// prefixed by names, the way the add dialog does, and returns the pieces.
function wireRecipientEditor(names) {
  const els = {
    restrict: element(names + '-recipient-restricted'),
    section: element(names + '-recipient-section'),
    list: element(names + '-recipient-list'),
    input: element(names + '-recipient-input'),
    add: element(names + '-recipient-add')
  };
  els.section.hidden = true;
  els.list.className = 'slist';
  const document = { getElementById: id => Object.values(els).find(el => el.id === id) || null, createElement: tag => new Element(tag) };
  // The panel ships with an empty-list placeholder; the editor keeps or drops
  // it as entries come and go.
  const empty = new Element('LI');
  empty.className = 'empty';
  empty.textContent = 'Add an address below to allow sending to it.';
  els.list.appendChild(empty);
  const factory = vm.runInNewContext('(' + INIT_RECIPIENT + ')', { document });
  // The editor is built by the code under test, not here: the list and the
  // entry field are the only handles the test keeps.
  const editor = factory({ names, item: 'Add an address below to allow sending to it.' });
  const open = () => els.restrict.checked && !els.section.hidden;
  return { els, editor, open, emptyText: () => {
    const empty = els.list.querySelector('.empty');
    return empty ? empty.textContent : '';
  } };
}

// wireSenderEditor builds one real initSenderEditor instance for the receiving
// (sender) allow list under the given id prefix.
function wireSenderEditor(prefix) {
  const els = {
    restrict: element(prefix + '-sender-restricted'),
    section: element(prefix + '-sender-section'),
    list: new Element('UL'),
    input: element(prefix + '-sender-input'),
    note: new Element('P'),
    approver: element(prefix + '-approver-email'),
    requireAuth: element(prefix + '-require-auth'),
    mxSection: element(prefix + '-require-auth-section'),
    add: element(prefix + '-sender-add')
  };
  els.section.hidden = true;
  const empty = new Element('LI');
  empty.className = 'empty';
  els.list.appendChild(empty);
  const document = { getElementById: id => Object.values(els).find(el => el.id === id) || null, createElement: tag => new Element(tag) };
    // IIFE_SOURCE opens with `(function`, so the wrapper supplies the outer `(`.
  const factory = SenderFactory(document);
  const editor = factory({
    list: els.list,
    input: els.input,
    note: els.note,
    approverEmail: els.approver,
    restrict: els.restrict,
    requireAuth: els.requireAuth,
    section: els.section,
    mxSection: els.mxSection,
    addBtn: els.add
  });
  const open = () => els.restrict.checked && !els.section.hidden;
  return { els, factory, editor, open };
}

// allowTabHandlers returns the source of each real `dlg._onAllowTab = function
// () {...}` in app.js, in order: the add dialog's first, then the edit dialog's.
function allowTabHandlers() {
  const marker = 'dlg._onAllowTab = function () {';
  const out = [];
  for (let at = root.indexOf(marker); at >= 0; at = root.indexOf(marker, at + 1)) {
    out.push(expressionAt(marker, at));
  }
  return out;
}

// runHandler runs one real handler with its two editors bound to the names the
// dialog closure uses for them.
function runHandler(src, recipientName, sender, recipient) {
  const fn = new Function('editor', recipientName, 'return ' + src.replace(/^dlg\._onAllowTab = /, ''))(sender.editor, recipient.editor);
  fn();
}

function world(prefix, senderOn, recipientOn) {
  const sender = wireSenderEditor(prefix);
  const recipient = wireRecipientEditor(prefix);
  sender.editor.setRestricted(senderOn);
  recipient.editor.set('', recipientOn);
  sender.els.input.focused = false;
  recipient.els.input.focused = false;
  return { sender, recipient };
}

function checkTabKeepsSettings() {
  const handlers = allowTabHandlers();
  assert.equal(handlers.length, 2, 'the add and edit dialogs each have one Allow list handler');
  const cases = [
    ['inbox-add', 'addRecipientEditor', handlers[0]],
    ['inbox', 'recipientEditor', handlers[1]]
  ];
  for (const [prefix, recipientName, src] of cases) {
    for (const [senderOn, recipientOn] of [[false, false], [false, true], [true, false], [true, true]]) {
      const w = world(prefix, senderOn, recipientOn);
      runHandler(src, recipientName, w.sender, w.recipient);
      const label = prefix + ' sender=' + senderOn + ' send=' + recipientOn;
      assert.equal(w.sender.els.restrict.checked, senderOn, label + ': the receiving restriction is unchanged');
      assert.equal(w.recipient.els.restrict.checked, recipientOn, label + ': the send restriction is unchanged');
      assert.equal(w.sender.els.input.focused, senderOn, label + ': the caret lands in an open receiving list first');
      assert.equal(w.recipient.els.input.focused, !senderOn && recipientOn, label + ': otherwise in an open send list');
    }
  }
}

// checkRecipientEditorCalls fails when app.js calls a recipient-editor method
// the editor does not return.
function checkRecipientEditorCalls() {
  const editor = wireRecipientEditor('inbox').editor;
  const called = new Set();
  for (const m of root.matchAll(/\b(?:addRecipientEditor|recipientEditor)\.(\w+)\(/g)) {
    called.add(m[1]);
  }
  assert.ok(called.size > 0, 'recipient editor calls found');
  for (const name of called) {
    assert.equal(typeof editor[name], 'function', 'recipient editor has ' + name + '()');
  }
}

// --- the add dialog's send list posts what create reads -----------------

function checkAddRecipientFields() {
  const w = wireRecipientEditor('inbox-add');
  assert.equal(w.emptyText(), 'Add an address below to allow sending to it.', 'the add list starts with its own empty line');
  assert.equal(w.editor.focusInput(), false, 'a closed send list takes no caret');
  w.els.restrict.checked = true;
  w.els.restrict.emit('change');
  assert.equal(w.open(), true, 'ticking the restriction opens the send list');
  w.els.input.value = 'someone@example.com';
  w.els.add.emit('click');
  const fields = w.els.list.nodes.filter(input => input.name === 'allowed_recipient').map(input => input.value);
  assert.deepEqual(fields, ['someone@example.com'], 'the send list posts allowed_recipient');
  assert.equal(w.editor.focusInput(), true, 'an open send list takes the caret');
  assert.equal(w.els.list.nodes.filter(input => input.name === 'allowed_recipient').length, 1, 'focusing never adds an entry');
}

checkTabKeepsSettings();
checkRecipientEditorCalls();
checkAddRecipientFields();
console.log('Inbox allow-tab interaction checks passed: tabKeepsSettings, recipientEditorCalls, addRecipientFields');
