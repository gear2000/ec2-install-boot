// Clicks through the UI in Chromium against `task ui-demo`, and writes the pictures to /shots.
// It fails on an error in the log of the browser. Used by: task ui-test
'use strict';
const { chromium } = require('playwright');

const BASE = 'http://127.0.0.1:8484/';
const WEB1 = 'i-0a1b2c3d4e5f60718';
const WEB2 = 'i-0b7e41c9a2d835f06';
const DB1 = 'i-0c18e5f3d7a9b4262';
const API1 = 'i-09d3a7c5e1f8b2640';
const SLOW = 60000;

const problems = [];
// The refusals of the API are answers with status 409 and 412. The browser logs them as errors, and the test asks for them.
const expected = /Failed to load resource: the server responded with a status of (409|412)/;

function watch(page, name) {
  page.on('console', m => {
    if ((m.type() === 'error' || m.type() === 'warning') && !expected.test(m.text())) problems.push(`${name}: console ${m.type()}: ${m.text()}`);
  });
  page.on('pageerror', e => problems.push(`${name}: page error: ${e.message}`));
  page.on('requestfailed', r => problems.push(`${name}: request failed: ${r.url()} ${r.failure()?.errorText}`));
}

function same(got, want, what) {
  if (got !== want) throw new Error(`${what}: got ${JSON.stringify(got)}, want ${JSON.stringify(want)}`);
}

async function waitForServer() {
  for (let i = 0; i < 180; i++) {
    try {
      if ((await fetch(BASE + 'api/bucket')).ok) return;
    } catch { /* not up yet */ }
    await new Promise(r => setTimeout(r, 1000));
  }
  throw new Error('the UI did not start in 3 minutes');
}

(async () => {
  await waitForServer();
  const browser = await chromium.launch();
  const context = await browser.newContext({ viewport: { width: 1400, height: 900 } });
  const page = await context.newPage();
  watch(page, 'page');
  // The pictures have no toast of an earlier step, and the bar of the form is in the page, not over it.
  const shot = async (name, fullPage = true) => {
    await page.evaluate(() => { document.querySelectorAll('.toast').forEach(t => t.remove()); window.scrollTo(0, 0); });
    const style = await page.addStyleTag({ content: '.save { position: static !important; }' });
    await page.screenshot({ path: `/shots/${name}.png`, fullPage });
    await style.evaluate(e => e.remove());
  };
  // open goes to a page and waits for its heading: a change of the hash alone does not reload the page.
  const open = async (hash, heading) => {
    await page.goto(BASE + hash);
    await page.locator('main h1', { hasText: heading }).first().waitFor();
  };
  const dialog = page.locator('#dlg');
  const settled = async (state, what) => {
    await page.locator('.title .pill').filter({ hasText: state }).waitFor({ timeout: SLOW });
    await page.locator('.note', { hasText: 'Reading again' }).waitFor({ state: 'detached', timeout: SLOW });
    console.log('ok:', what);
  };

  try {
    // Machines
    await open('#/machines', 'Machines');
    await page.locator('#rows tr').nth(6).waitFor();
    same(await page.locator('#rows tr').count(), 7, 'machines');
    same(await page.locator('#rows tr').first().locator('.name').innerText(), 'api-01', 'the machine with a problem is first');
    await page.locator('nav#nav .num').first().waitFor();
    await shot('machines');
    await page.locator('#theme').click();
    await shot('machines-light');
    await page.locator('#theme').click();
    await page.setViewportSize({ width: 390, height: 844 });
    same(await page.evaluate(() => document.documentElement.scrollWidth), 390, 'machines fit the phone');
    await shot('machines-mobile');
    await page.locator('#menu').click();
    await page.locator('#side').waitFor();
    await page.keyboard.press('Escape');
    await page.locator('#side').waitFor({ state: 'hidden' });
    await page.setViewportSize({ width: 1400, height: 900 });
    await page.fill('#q', 'missing');
    await page.locator('#rows .none').waitFor();
    await page.fill('#q', 'web');
    same(await page.locator('#rows tr').count(), 4, 'find');
    await page.fill('#q', '');
    await page.selectOption('#def', 'api');
    same(await page.locator('#rows tr').count(), 2, 'filter by definition');
    await page.selectOption('#def', '');
    await page.locator('.chip', { hasText: 'Need you' }).click();
    same(await page.locator('#rows tr').count(), 1, 'filter by state');
    await page.locator('.chip', { hasText: 'All' }).click();
    await page.check('#pending');
    same(await page.locator('#rows tr').count(), 2, 'only with a pending file');
    await page.uncheck('#pending');
    console.log('ok: machines');

    // Check: one finding
    await open('#/check', 'Bucket check');
    await page.locator('.finds li').first().waitFor();
    same(await page.locator('.finds li').count(), 1, 'findings');
    await shot('check');
    await page.getByRole('button', { name: 'Check again' }).click();
    await page.locator('.finds li').first().waitFor();
    console.log('ok: check');

    // The pages that are only read
    await open('#/definitions', 'Definitions');
    await page.locator('.card').nth(2).waitFor();
    await shot('definitions');
    await open('#/scripts', 'Scripts');
    await page.locator('#main tbody tr').nth(2).waitFor();
    await shot('scripts');
    await open('#/scripts/10-hostname.sh', '10-hostname.sh');
    await page.locator('#script-body').waitFor();
    await shot('script');
    await open('#/machines/' + WEB1, 'web-01');
    await page.locator('#s-own').waitFor();
    same(await page.locator('#own-TRANSITION').isVisible(), false, 'machine form starts closed');
    await page.locator('.said p', { hasText: 'rocky:9-stage2' }).waitFor();
    await shot('machine');
    await page.locator('#theme').click();
    await shot('machine-light');
    await page.locator('#theme').click();

    // Hold, and clear hold, with the reads every 3 seconds
    await page.getByRole('button', { name: 'Hold', exact: true }).click();
    await dialog.getByText('touches no disk').waitFor();
    await dialog.getByRole('button', { name: 'Hold', exact: true }).click();
    await page.locator('.note', { hasText: 'Reading again' }).waitFor();
    await settled('Holding', 'hold');
    await page.getByRole('button', { name: 'Clear hold', exact: true }).first().click();
    await dialog.getByRole('button', { name: 'Clear hold', exact: true }).click();
    await settled('Stage 2', 'clear hold');

    // A plain reboot reads again too
    await page.getByRole('button', { name: 'Reboot', exact: true }).click();
    await page.locator('.note', { hasText: 'Reading again' }).waitFor();
    await settled('Stage 2', 'reboot');

    // Install of one machine: it confirms before anything is sent
    let sent = 0;
    const count = r => { if (r.url().includes('/api/instances/install')) sent++; };
    page.on('request', count);
    await open('#/machines/' + DB1, 'db-01');
    await page.getByRole('button', { name: 'Install', exact: true }).click();
    await dialog.getByRole('button', { name: 'Wipe disk 1 and install' }).waitFor();
    same(sent, 0, 'requests before the confirm');
    same(await dialog.locator('input[type=checkbox]').count(), 1, 'only the reboot box');
    await shot('install-confirm', false);
    await dialog.getByRole('button', { name: 'Cancel' }).click();
    same(sent, 0, 'requests after cancel');
    await page.getByRole('button', { name: 'Install', exact: true }).click();
    await dialog.getByRole('button', { name: 'Wipe disk 1 and install' }).click();
    await page.locator('.note', { hasText: 'Reading again' }).waitFor();
    await settled('Stage 2', 'install');
    page.off('request', count);

    // Install of two machines: the API wants yes, and the dialog shows its sentences
    await open('#/machines', 'Machines');
    await page.locator(`input[aria-label="Select web-01"]`).check();
    await page.locator(`input[aria-label="Select web-02"]`).check();
    await page.getByRole('button', { name: 'Install', exact: true }).click();
    await dialog.getByRole('button', { name: 'Wipe disk 1 and install' }).click();
    await dialog.getByText('this is for 2 instances').waitFor();
    same(await dialog.locator('input[type=checkbox]').count(), 0, 'no box to tick in the second dialog');
    await dialog.getByRole('button', { name: 'Cancel' }).click();
    console.log('ok: install');

    // Hold without a reboot: the file is written, and nothing reads again
    await open('#/machines/' + WEB2, 'web-02');
    await page.getByRole('button', { name: 'Hold', exact: true }).click();
    await dialog.locator('input[type=checkbox]').uncheck();
    await dialog.getByRole('button', { name: 'Hold', exact: true }).click();
    await page.getByRole('button', { name: 'Clear hold', exact: true }).first().waitFor();
    same(await page.locator('.note', { hasText: 'Reading again' }).count(), 0, 'no reads without a reboot');
    await page.getByRole('button', { name: 'Clear hold', exact: true }).first().click();
    await dialog.locator('input[type=checkbox]').uncheck();
    await dialog.getByRole('button', { name: 'Clear hold', exact: true }).click();
    await page.getByRole('button', { name: 'Hold', exact: true }).waitFor();

    // A reboot is refused while install is pending
    await page.getByRole('button', { name: 'Install', exact: true }).click();
    await dialog.locator('input[type=checkbox]').uncheck();
    await dialog.getByRole('button', { name: 'Wipe disk 1 and install' }).click();
    await page.getByRole('button', { name: 'Clear install' }).first().waitFor();
    await page.getByRole('button', { name: 'Reboot', exact: true }).click();
    await dialog.getByText('pending install').waitFor();
    same(await dialog.getByRole('button').count(), 1, 'a refusal has only Close');
    await dialog.getByRole('button', { name: 'Close' }).click();
    await page.getByRole('button', { name: 'Clear install' }).first().click();
    await page.getByRole('button', { name: 'Install', exact: true }).waitFor();
    console.log('ok: refusal of a reboot');

    // The values of one machine
    await page.getByText('Change for this machine').click();
    await page.locator('#own-TRANSITION').selectOption('kexec');
    await page.getByRole('button', { name: 'Save the values of this machine' }).click();
    await page.locator('#s-values tr', { hasText: 'TRANSITION' }).filter({ hasText: `instances/${WEB2}/definition.env` }).waitFor();
    await page.getByText('Change for this machine').click();
    await page.locator('#own-TRANSITION').selectOption('');
    await page.getByRole('button', { name: 'Save the values of this machine' }).click();
    await page.locator('#s-values tr', { hasText: 'TRANSITION' }).filter({ hasText: '(the default)' }).waitFor();
    console.log('ok: values of a machine');

    // A definition: look, edit, save, a second save over the first, create, delete
    await open('#/definitions/web', 'web');
    await page.locator('#f-STAGE1_IMAGE').waitFor();
    await shot('definition');
    await page.locator('input[name=TRANSITION][value=kexec]').check();
    await page.getByRole('group', { name: 'Stage 2 scripts' }).locator('input[value="20-ssh-keys.sh"]').check();
    await page.getByRole('button', { name: 'Save the definition' }).click();
    await page.locator('.note.is-ok', { hasText: 'of each instance that uses it' }).waitFor();
    const second = await context.newPage();
    watch(second, 'second page');
    await second.goto(BASE + '#/definitions/web');
    await second.locator('#f-STAGE1_IMAGE').waitFor();
    await second.locator('input[name=TRANSITION][value=switchroot]').check();
    await second.getByRole('button', { name: 'Save the definition' }).click();
    await second.locator('.note.is-ok').waitFor();
    await page.locator('input[name=TRANSITION][value=switchroot]').check();
    await page.getByRole('button', { name: 'Save the definition' }).click();
    await page.locator('.note.is-bad', { hasText: 'Somebody changed this definition' }).waitFor();
    await page.getByRole('button', { name: 'Load it again' }).click();
    await page.locator('#f-STAGE1_IMAGE').waitFor();
    await page.locator('input[name=TRANSITION][value=switchroot]:checked').waitFor();
    await second.close();
    console.log('ok: definition and 412');

    await open('#/new-definition', 'New definition');
    await page.fill('#dn', 'staging');
    await page.fill('#f-STAGE1_IMAGE', 'docker.io/config0/ec2-boot-image-rocky:10-stage1');
    await page.fill('#f-STAGE2_IMAGE', 'docker.io/config0/ec2-boot-image-rocky:10-stage2');
    await page.getByRole('group', { name: 'Stage 2 scripts' }).locator('input[value="30-agent.sh"]').check();
    await page.getByRole('button', { name: 'Create the definition' }).click();
    await page.locator('main h1', { hasText: 'staging' }).waitFor();
    await page.getByRole('button', { name: 'Delete staging' }).click();
    await dialog.getByRole('button', { name: 'Delete staging' }).click();
    await page.locator('main h1', { hasText: 'Definitions' }).waitFor();
    await page.locator('.card').nth(2).waitFor();
    same(await page.locator('.card', { hasText: 'staging' }).count(), 0, 'the deleted definition');
    console.log('ok: create and delete a definition');

    // The delete of a definition in use is refused
    await open('#/definitions/web', 'web');
    same(await page.getByRole('button', { name: 'Delete web' }).isDisabled(), true, 'delete of a definition in use');

    // A script: upload with a file, edit, delete; the refusal names the definition
    await open('#/new-script', 'Upload a script');
    await page.setInputFiles('#script-file', { name: 'upload.sh', mimeType: 'text/x-shellscript', buffer: Buffer.from('#!/bin/bash\necho hello\n') });
    await page.waitForFunction(() => document.querySelector('#script-body').value.includes('echo hello'));
    same(await page.inputValue('#sn'), 'upload.sh', 'the name from the file');
    await page.getByRole('button', { name: 'Upload the script' }).click();
    await page.locator('main h1', { hasText: 'upload.sh' }).waitFor();
    await page.fill('#script-body', '#!/bin/bash\necho changed\n');
    await page.getByRole('button', { name: 'Save the script' }).click();
    await dialog.getByText('has other content').waitFor();
    await dialog.getByRole('button', { name: 'Replace the script' }).click();
    await page.locator('.note.is-ok', { hasText: 'Stage 2 gets it only at the next install of a machine' }).waitFor();
    await page.fill('#script-body', '#!/bin/bash\necho again\n');
    await page.getByRole('button', { name: 'Save the script' }).click();
    await dialog.getByRole('button', { name: 'Replace the script' }).click();
    await page.locator('.note.is-ok', { hasText: 'written to scripts/upload.sh' }).waitFor();
    await page.getByRole('button', { name: 'Delete', exact: true }).click();
    await dialog.getByRole('button', { name: 'Delete upload.sh' }).click();
    await page.locator('main h1', { hasText: 'Scripts' }).waitFor();
    await page.locator('#main tbody tr').first().waitFor();
    same(await page.locator('#main tbody tr', { hasText: 'upload.sh' }).count(), 0, 'the deleted script');

    await open('#/scripts/10-hostname.sh', '10-hostname.sh');
    await page.getByRole('button', { name: 'Delete', exact: true }).click();
    await dialog.getByRole('button', { name: 'Delete 10-hostname.sh' }).click();
    await dialog.getByText('is named by definitions/web/definition.env').waitFor();
    await dialog.getByRole('button', { name: 'Close' }).click();
    console.log('ok: scripts');

    // The machine that failed shows its report
    await open('#/machines/' + API1, 'api-01');
    await page.locator('.said p', { hasText: 'stage 1 could not boot stage 2' }).waitFor();
    await page.locator('.said pre', { hasText: 'staying in stage 0' }).waitFor();
    same(await page.locator('.head .btn.bad').innerText(), 'Install', 'install warns on a failed machine');
    console.log('ok: a failed machine');
  } catch (e) {
    problems.push(`the test stopped: ${e.stack}`);
    await page.screenshot({ path: '/shots/failure.png', fullPage: true }).catch(() => {});
  }
  await browser.close();
  if (problems.length) {
    console.error(problems.join('\n'));
    process.exit(1);
  }
  console.log('all steps passed, and the log of the browser has no error');
})();
