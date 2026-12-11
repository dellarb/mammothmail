const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const source = fs.readFileSync('internal/httpapp/assets/app.js', 'utf8');
const start = source.indexOf('(function () {', source.indexOf('// Select-all with'));
const end = source.indexOf('\n})();', start);
const swapStart = source.indexOf('function swapFragment(');
const swapEnd = source.indexOf('// fetchFragment', swapStart);
assert.ok(start >= 0 && end > start && swapStart >= 0 && swapEnd > swapStart);

function control(id = '', selector = '') {
  const listeners = {};
  return {
    id,
    checked: false,
    matches: value => value === selector,
    addEventListener: (type, handler) => { listeners[type] = handler; },
    dispatch: (type, target) => listeners[type]?.({ target })
  };
}

for (const formID of ['bulk-form', 'drafts-bulk-form']) {
  const boxSelector = 'input[name=ids][form=' + formID + ']';
  const scope = { value: 'page' };
  const allLink = control();
  const clearLink = control();
  const pageCount = {};
  const pageSpan = {};
  const allSpan = {};
  const banner = {
    hidden: true,
    getAttribute: () => '5',
    querySelectorAll: () => [],
    querySelector: selector => ({
      '[data-select-page]': pageSpan,
      '[data-select-all-span]': allSpan,
      '[data-page-count]': pageCount,
      '[data-select-all-link]': allLink,
      '[data-clear-selection]': clearLink
    })[selector]
  };
  let header = formID === 'bulk-form' ? null : control('select-all');
  let boxes = header ? [control('', boxSelector)] : [];
  const document = Object.assign(control(), {
    getElementById: id => {
      if (id === formID) return { id, querySelector: () => scope };
      return id === 'select-all' ? header : null;
    },
    querySelector: () => banner,
    querySelectorAll: selector => selector === boxSelector ? boxes : []
  });
  vm.runInNewContext(source.slice(start, end + '\n})();'.length), { document });

  // A live fragment can replace the entire list, including an empty state.
  header = control('select-all');
  boxes = [control('', boxSelector), control('', boxSelector)];
  function change(input, checked) {
    input.checked = checked;
    input.dispatch('change', input);
    document.dispatch('change', input);
  }

  change(header, true);
  assert.ok(boxes.every(box => box.checked), formID + ' selects the replacement rows');
  assert.equal(pageCount.textContent, '2');
  assert.equal(pageSpan.hidden, false);

  allLink.dispatch('click');
  assert.equal(scope.value, 'all');
  change(boxes[0], false);
  assert.equal(scope.value, 'page');
  assert.equal(header.indeterminate, true);
  assert.equal(banner.hidden, true);

  change(header, true);
  allLink.dispatch('click');
  change(header, false);
  assert.equal(scope.value, 'page');
  assert.ok(boxes.every(box => !box.checked));

  change(header, true);
  allLink.dispatch('click');
  clearLink.dispatch('click');
  assert.equal(scope.value, 'page');
  assert.equal(header.checked, false);
  assert.ok(boxes.every(box => !box.checked));

  // A fragment requested while nothing was selected can arrive after a click.
  let replacements = 0;
  const part = {
    current: { parentNode: { replaceChild: () => { replacements++; } } },
    incoming: {}
  };
  const swapFragment = vm.runInNewContext(source.slice(swapStart, swapEnd) + '\nswapFragment;', {
    canSwap: () => boxes.every(box => !box.checked),
    signature: node => node === part.current ? 'current' : 'incoming'
  });
  change(boxes[0], true);
  swapFragment(part);
  assert.equal(replacements, 0, 'the in-flight fragment preserves selection');
  change(boxes[0], false);
  swapFragment(part);
  assert.equal(replacements, 1, 'an unselected list can still refresh');
}

console.log('bulk-selection check passed');
