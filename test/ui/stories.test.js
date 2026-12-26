// The user stories of docs/user-stories.md, in Chromium against `task ui-demo`. The operator only clicks and types. After each step the test reads the
// files in the fake S3 and the calls that reached the fake EC2 and S3, through the control of the demo. What the fake cannot show (a real boot, disk 1,
// the SSM shell, a script that runs) is not tested here. Used by: task ui-test
'use strict';
const { chromium } = require('playwright');

const BASE = 'http://127.0.0.1:8484/';
const CONTROL = 'http://127.0.0.1:8486/control/';
const SLOW = 90000;
const COMMIT = '5f0c1b8e7a3d49a6b2c1e8f04d7a9b3c6e1f2a85';
const ROCKY = 'docker.io/config0/ec2-boot-image-rocky';
const UBUNTU = 'docker.io/config0/ec2-boot-image-ubuntu';

const problems = [];
// The refusals of the API are answers with status 409 and 412. The browser logs them as errors, and the test asks for them.
const expected = /Failed to load resource: the server responded with a status of (409|412)/;

const same = (got, want, what) => {
  if (JSON.stringify(got) !== JSON.stringify(want)) throw new Error(`${what}: got ${JSON.stringify(got)}, want ${JSON.stringify(want)}`);
};
const has = (text, part, what) => {
  if (!text.includes(part)) throw new Error(`${what}: ${JSON.stringify(text)} has no ${JSON.stringify(part)}`);
};

// The control of the demo: the objects of the bucket, and the calls that changed something since the last read.
const control = async (path, method = 'GET') => {
  const r = await fetch(CONTROL + path, { method });
  if (!r.ok) throw new Error(`${path}: ${r.status}`);
  return r;
};
const keys = async prefix => (await control('keys?prefix=' + encodeURIComponent(prefix))).json();
const file = async key => (await control('file?key=' + encodeURIComponent(key))).text();
const calls = async () => (await (await control('calls')).json()).filter(c => !c.includes('(dry run)'));
const launch = async (name, group = 'story') => (await (await control(`launch?name=${name}&group=${group}`, 'POST')).text());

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
  page.on('console', m => {
    if ((m.type() === 'error' || m.type() === 'warning') && !expected.test(m.text())) problems.push(`console ${m.type()}: ${m.text()}`);
  });
  page.on('pageerror', e => problems.push(`page error: ${e.message}`));
  // A reload aborts the reads of the page that it leaves.
  page.on('requestfailed', r => r.failure()?.errorText !== 'net::ERR_ABORTED' && problems.push(`request failed: ${r.url()} ${r.failure()?.errorText}`));

  const dialog = page.locator('#dlg');
  const open = async (hash, heading) => {
    await page.goto(BASE + hash);
    await page.locator('main h1', { hasText: heading }).first().waitFor();
  };
  const pill = text => page.locator('.title .pill').filter({ hasText: text });
  // The page of a machine that is moving reads again by itself, until it has settled.
  const settled = async state => {
    await pill(state).waitFor({ timeout: SLOW });
    await page.locator('.note', { hasText: 'Reading again' }).waitFor({ state: 'detached', timeout: SLOW });
  };
  // A machine that was rebooted somewhere else stays in stage 0 until its first new report, and the page does not watch that. Read it again.
  const untilStage2 = async (id, name) => {
    await open('#/machines/' + id, name);
    for (let i = 0; i < 30; i++) {
      await page.reload();
      await page.locator('main h1', { hasText: name }).first().waitFor();
      if (await pill('Stage 2').waitFor({ timeout: 3000 }).then(() => true, () => false)) return;
    }
    throw new Error(`${name} did not reach stage 2: ${await keys('instances/' + id + '/')} ${await file('instances/' + id + '/report')} ${await calls()}`);
  };
  const button = (name, exact = true) => page.getByRole('button', { name, exact });
  const done = what => console.log('ok:', what);

  try {
    await calls();

    // Story 1: a new machine starts, and the list shows it in stage 0.
    const m1 = await launch('story-01');
    const m3 = await launch('story-03');
    const m4 = await launch('story-04');
    await open('#/machines', 'Machines');
    const row = name => page.locator('#rows tr', { hasText: name });
    await row('story-01').waitFor();
    has(await row('story-01').innerText(), 'Stays in stage 0', 'story 1: the state of the new machine');
    same(await keys('instances/' + m1 + '/'), ['instances/' + m1 + '/report'], 'story 1: the files of the new machine');
    has(await file(`instances/${m1}/report`), 'disk 0 has no stage 1', 'story 1: the report');
    same(await calls(), [], 'story 1: the list changed nothing');
    done('story 1: a new machine is in the list, in stage 0');

    // Story 2: upload a stage 2 script, make a definition with a pair of commit tags and the script, give it to the machine.
    await open('#/new-script', 'Upload a script');
    await page.setInputFiles('#script-file', { name: 'story-hello.sh', mimeType: 'text/x-shellscript', buffer: Buffer.from('#!/bin/bash\necho hello > /etc/story\n') });
    await page.waitForFunction(() => document.querySelector('#script-body').value.includes('echo hello'));
    await page.getByRole('button', { name: 'Upload the script' }).click();
    await page.locator('main h1', { hasText: 'story-hello.sh' }).waitFor();
    same(await file('scripts/story-hello.sh'), '#!/bin/bash\necho hello > /etc/story\n', 'story 2: the script in S3');
    same(await calls(), ['s3:PutObject scripts/story-hello.sh'], 'story 2: the calls of the upload');
    await open('#/new-definition', 'New definition');
    await page.fill('#dn', 'rocky10');
    await page.fill('#f-STAGE1_IMAGE', `${ROCKY}:${COMMIT}-10-stage1`);
    await page.fill('#f-STAGE2_IMAGE', `${ROCKY}:${COMMIT}-10-stage2`);
    await page.getByRole('group', { name: 'Stage 2 scripts' }).locator('input[value="story-hello.sh"]').check();
    await page.getByRole('button', { name: 'Create the definition' }).click();
    await page.locator('main h1', { hasText: 'rocky10' }).waitFor();
    const written = await file('definitions/rocky10/definition.env');
    has(written, `STAGE1_IMAGE=${ROCKY}:${COMMIT}-10-stage1`, 'story 2: the definition');
    has(written, `STAGE2_IMAGE=${ROCKY}:${COMMIT}-10-stage2`, 'story 2: the definition');
    has(written, 'STAGE2_SCRIPTS=story-hello.sh', 'story 2: the definition');
    same(await calls(), ['s3:PutObject definitions/rocky10/definition.env'], 'story 2: the calls of the definition');
    for (const id of [m1, m3, m4]) {
      await open('#/machines/' + id, 'story-0');
      await page.getByText('Change for this machine').click();
      await page.locator('#own-DEFINITION').selectOption('rocky10');
      await page.getByRole('button', { name: 'Save the values of this machine' }).click();
      await page.locator('#s-values tr', { hasText: 'STAGE2_SCRIPTS' }).filter({ hasText: 'story-hello.sh' }).waitFor();
      same(await file(`instances/${id}/definition.env`), 'DEFINITION=rocky10\n', 'story 2: the definition of the machine');
    }
    same(await calls(), [m1, m3, m4].map(id => `s3:PutObject instances/${id}/definition.env`), 'story 2: the calls of the three machines');
    done('story 2: script, definition and the machines that use it');

    // Story 3: install the machine. The question names it, and says that disk 1 is wiped. Cancel changes nothing.
    await open('#/machines/' + m1, 'story-01');
    await button('Install').click();
    has(await dialog.innerText(), 'story-01', 'story 3: the question names the machine');
    has(await dialog.innerText(), m1, 'story 3: the question has the id');
    has(await dialog.innerText(), 'What is on disk 1 is lost', 'story 3: the question says what is lost');
    await dialog.getByRole('button', { name: 'Cancel' }).click();
    same(await calls(), [], 'story 3: cancel makes no call');
    same(await keys('instances/' + m1 + '/'), [`instances/${m1}/definition.env`, `instances/${m1}/report`], 'story 3: cancel changes no file');
    await page.waitForFunction(() => [...document.querySelectorAll('button[data-act]')].some(b => b.textContent === 'Install' && !b.disabled));
    await button('Install').click();
    await dialog.getByRole('button', { name: 'Wipe disk 1, install and reboot' }).click();
    await page.locator('.note', { hasText: 'Reading again' }).waitFor();
    same(await calls(), [`s3:PutObject instances/${m1}/install`, `ec2:RebootInstances ${m1}`], 'story 3: the calls of the install');
    await settled('Stage 2');
    same(await keys('instances/' + m1 + '/'), [`instances/${m1}/definition.env`, `instances/${m1}/report`], 'story 3: stage 0 deleted install');
    let report = await file(`instances/${m1}/report`);
    has(report, ` left\n`, 'story 3: the report');
    has(report, `installed ${ROCKY}:${COMMIT}-10-stage2`, 'story 3: the report names the image of the definition');
    done('story 3: install, with cancel first');

    // Story 4: hold with a reboot. The machine stays in stage 0. Clear hold lets it go on.
    await button('Hold').click();
    await dialog.getByRole('button', { name: 'Hold', exact: true }).click();
    await page.locator('.note', { hasText: 'Reading again' }).waitFor();
    same(await calls(), [`s3:PutObject instances/${m1}/hold`, `ec2:RebootInstances ${m1}`], 'story 4: the calls of the hold');
    await settled('Holding');
    has(await file(`instances/${m1}/report`), 'hold is in S3: staying in stage 0', 'story 4: the report');
    same((await keys('instances/' + m1 + '/')).includes(`instances/${m1}/hold`), true, 'story 4: hold is in S3');
    await button('Clear hold').first().click();
    await dialog.getByRole('button', { name: 'Clear hold', exact: true }).click();
    await page.locator('.note', { hasText: 'Reading again' }).waitFor();
    same(await calls(), [`s3:DeleteObject instances/${m1}/hold`, `ec2:RebootInstances ${m1}`], 'story 4: the calls of clear hold');
    await settled('Stage 2');
    same((await keys('instances/' + m1 + '/')).includes(`instances/${m1}/hold`), false, 'story 4: hold is gone');
    done('story 4: hold and clear hold, with a reboot');

    // Story 5: two machines at once, to Ubuntu 26.04 through a changed definition.
    await open('#/definitions/rocky10', 'rocky10');
    await page.fill('#f-STAGE1_IMAGE', `${UBUNTU}:26.04-stage1`);
    await page.fill('#f-STAGE2_IMAGE', `${UBUNTU}:26.04-stage2`);
    await page.getByRole('button', { name: 'Save the definition' }).click();
    await page.locator('.note.is-ok', { hasText: 'of each instance that uses it' }).waitFor();
    has(await file('definitions/rocky10/definition.env'), `STAGE2_IMAGE=${UBUNTU}:26.04-stage2`, 'story 5: the changed definition');
    await calls();
    await open('#/machines', 'Machines');
    await page.locator(`input[aria-label="Select story-03"]`).check();
    await page.locator(`input[aria-label="Select story-04"]`).check();
    await button('Install').click();
    for (const part of ['story-03', m3, 'story-04', m4]) has(await dialog.innerText(), part, 'story 5: the question names both machines');
    await dialog.getByRole('button', { name: 'Wipe disk 1, install and reboot' }).click();
    await dialog.getByText('this is for 2 instances').waitFor();
    await dialog.getByRole('button', { name: 'Wipe disk 1, install and reboot' }).click();
    await page.locator('.toast', { hasText: m4 }).waitFor();
    const batch = await calls();
    same(batch.filter(c => c.startsWith('s3:')).sort(), [`s3:PutObject instances/${m3}/install`, `s3:PutObject instances/${m4}/install`].sort(), 'story 5: the install files');
    same(batch.filter(c => c.startsWith('ec2:')).join(' ').split(' ').filter(x => x.startsWith('i-')).sort(), [m3, m4].sort(), 'story 5: the reboots');
    for (const [id, name] of [[m3, 'story-03'], [m4, 'story-04']]) {
      await untilStage2(id, name);
      has(await file(`instances/${id}/report`), `installed ${UBUNTU}:26.04-stage2`, 'story 5: the machine is Ubuntu');
    }
    done('story 5: two machines, Ubuntu');

    // Story 6: boot local with an install pending. Stage 2 boots and the install stays. Clear local, then clear install.
    await open('#/machines/' + m1, 'story-01');
    await button('Install').click();
    await dialog.locator('input[type=checkbox]').uncheck();
    await dialog.getByRole('button', { name: 'Set install' }).click();
    await button('Clear install').first().waitFor();
    await button('Boot local').click();
    await dialog.getByRole('button', { name: 'Boot local', exact: true }).click();
    await page.locator('.note', { hasText: 'Reading again' }).waitFor();
    await pill('Stage 2').waitFor({ timeout: SLOW });
    await page.locator('.note', { hasText: 'Reading again' }).waitFor({ state: 'detached', timeout: SLOW });
    same(await calls(), [`s3:PutObject instances/${m1}/install`, `s3:PutObject instances/${m1}/local`, `ec2:RebootInstances ${m1}`], 'story 6: the calls');
    same(await keys('instances/' + m1 + '/'), [`instances/${m1}/definition.env`, `instances/${m1}/install`, `instances/${m1}/local`, `instances/${m1}/report`], 'story 6: install is left');
    has(await file(`instances/${m1}/report`), ` left\n`, 'story 6: stage 0 did not install');
    await button('Clear local').first().click();
    await dialog.locator('input[type=checkbox]').uncheck();
    await dialog.getByRole('button', { name: 'Clear local', exact: true }).click();
    await dialog.getByText('install').first().waitFor();
    await dialog.getByRole('button', { name: /^Clear local/ }).click();
    await page.getByRole('button', { name: 'Clear install' }).first().waitFor();
    await button('Clear install').first().click();
    await button('Install').waitFor();
    same(await keys('instances/' + m1 + '/'), [`instances/${m1}/definition.env`, `instances/${m1}/report`], 'story 6: local and install are gone');
    await calls();
    done('story 6: boot local with a pending install');

    // Story 7: a reboot asks first, and reboots only this machine.
    await button('Reboot').click();
    has(await dialog.innerText(), 'story-01', 'story 7: the question names the machine');
    await dialog.getByRole('button', { name: 'Cancel' }).click();
    same(await calls(), [], 'story 7: cancel makes no call');
    await button('Reboot').click();
    await dialog.getByRole('button', { name: 'Reboot', exact: true }).click();
    await page.locator('.note', { hasText: 'Reading again' }).waitFor();
    same(await calls(), [`ec2:RebootInstances ${m1}`], 'story 7: only this machine');
    await settled('Stage 2');
    done('story 7: reboot');

    // Story 8: own values win over the definition. The definition says Ubuntu, the machine says Rocky 9.
    await page.getByText('Change for this machine').click();
    await page.fill('#own-STAGE1_IMAGE', `${ROCKY}:9-stage1`);
    await page.fill('#own-STAGE2_IMAGE', `${ROCKY}:9-stage2`);
    await page.getByRole('button', { name: 'Save the values of this machine' }).click();
    await page.locator('#s-values tr', { hasText: 'STAGE2_IMAGE' }).filter({ hasText: `instances/${m1}/definition.env` }).waitFor();
    has(await file(`instances/${m1}/definition.env`), `STAGE2_IMAGE=${ROCKY}:9-stage2`, 'story 8: the own file');
    await button('Install').click();
    await dialog.getByRole('button', { name: 'Wipe disk 1, install and reboot' }).click();
    await page.locator('.note', { hasText: 'Reading again' }).waitFor();
    await settled('Stage 2');
    has(await file(`instances/${m1}/report`), `installed ${ROCKY}:9-stage2`, 'story 8: the machine uses its own image');
    has(await file('definitions/rocky10/definition.env'), `STAGE2_IMAGE=${UBUNTU}:26.04-stage2`, 'story 8: the definition is as it was');
    await calls();
    done('story 8: own values');

    // Story 9: a definition with an image that does not exist. Check finds it, and the operator repairs it.
    await open('#/new-definition', 'New definition');
    await page.fill('#dn', 'typo');
    await page.fill('#f-STAGE1_IMAGE', `${ROCKY}:10-stage1`);
    await page.fill('#f-STAGE2_IMAGE', `${ROCKY}:10-stage3`);
    await page.getByRole('button', { name: 'Create the definition' }).click();
    await page.locator('main h1', { hasText: 'typo' }).waitFor();
    await open('#/check', 'Bucket check');
    await page.locator('.finds li', { hasText: 'definitions/typo/definition.env' }).waitFor();
    has(await page.locator('.finds li', { hasText: 'definitions/typo/definition.env' }).innerText(), `${ROCKY}:10-stage3`, 'story 9: the finding names the image');
    await open('#/definitions/typo', 'typo');
    await page.fill('#f-STAGE2_IMAGE', `${ROCKY}:10-stage2`);
    await page.getByRole('button', { name: 'Save the definition' }).click();
    await page.locator('.note.is-ok').waitFor();
    has(await file('definitions/typo/definition.env'), `STAGE2_IMAGE=${ROCKY}:10-stage2`, 'story 9: the repair');
    await open('#/check', 'Bucket check');
    await page.getByRole('button', { name: 'Check again' }).click();
    await page.waitForTimeout(1500);
    same(await page.locator('.finds li', { hasText: 'definitions/typo/definition.env' }).count(), 0, 'story 9: no finding after the repair');
    done('story 9: a wrong image name, found and repaired');

    // Story 10: a terminated machine, then one that EC2 does not know. Forget deletes the folder.
    const m6 = await launch('story-06');
    await control(`state?id=${m6}&state=terminated`, 'POST');
    await open('#/machines', 'Machines');
    has(await row('story-06').innerText(), 'Gone', 'story 10: a terminated machine is gone');
    await control(`state?id=${m6}&state=gone`, 'POST');
    await open('#/machines', 'Machines');
    has(await row('story-06').innerText(), 'Gone', 'story 10: a machine that EC2 does not know is gone');
    await calls();
    await row('story-06').getByRole('button', { name: 'Forget' }).click();
    await row('story-06').waitFor({ state: 'detached' });
    same(await keys('instances/' + m6 + '/'), [], 'story 10: the folder is deleted');
    same(await calls(), [`s3:DeleteObject instances/${m6}/report`], 'story 10: the calls of forget');
    // A definition and a script that are in use are refused with the reason. Unused ones go.
    await open('#/definitions/rocky10', 'rocky10');
    await button('Delete rocky10').click();
    await dialog.getByRole('button', { name: 'Delete rocky10' }).click();
    await dialog.getByText('in use by').waitFor();
    await dialog.getByRole('button', { name: 'Close' }).click();
    await open('#/scripts/story-hello.sh', 'story-hello.sh');
    await button('Delete').click();
    await dialog.getByRole('button', { name: 'Delete story-hello.sh' }).click();
    await dialog.getByText('is named by definitions/rocky10/definition.env').waitFor();
    await dialog.getByRole('button', { name: 'Close' }).click();
    same(await calls(), [], 'story 10: the refusals delete nothing');
    has((await keys('definitions/')).join(' '), 'definitions/rocky10/definition.env', 'story 10: the used definition is still there');
    has((await keys('scripts/')).join(' '), 'scripts/story-hello.sh', 'story 10: the used script is still there');
    await open('#/definitions/typo', 'typo');
    await button('Delete typo').click();
    await dialog.getByRole('button', { name: 'Delete typo' }).click();
    await page.locator('main h1', { hasText: 'Definitions' }).waitFor();
    same((await keys('definitions/typo/')), [], 'story 10: the unused definition is deleted');
    await open('#/new-script', 'Upload a script');
    await page.setInputFiles('#script-file', { name: 'story-unused.sh', mimeType: 'text/x-shellscript', buffer: Buffer.from('#!/bin/bash\ntrue\n') });
    await page.waitForFunction(() => document.querySelector('#script-body').value.includes('true'));
    await page.getByRole('button', { name: 'Upload the script' }).click();
    await page.locator('main h1', { hasText: 'story-unused.sh' }).waitFor();
    await button('Delete').click();
    await dialog.getByRole('button', { name: 'Delete story-unused.sh' }).click();
    await page.locator('main h1', { hasText: 'Scripts' }).waitFor();
    same(await keys('scripts/story-unused'), [], 'story 10: the unused script is deleted');
    done('story 10: gone machines, forget, and deletes');
  } catch (e) {
    problems.push(`the test stopped: ${e.stack}`);
    await page.screenshot({ path: '/shots/stories-failure.png', fullPage: true }).catch(() => {});
  }
  await browser.close();
  if (problems.length) {
    console.error(problems.join('\n'));
    process.exit(1);
  }
  console.log('all stories passed, and the log of the browser has no error');
})();
