// Run from the repository root with Playwright and local Chrome installed.
const {chromium} = require('playwright');
const {spawn} = require('node:child_process');
const {randomBytes} = require('node:crypto');
const {mkdtempSync, readFileSync, rmSync, existsSync} = require('node:fs');
const {tmpdir} = require('node:os');
const {join} = require('node:path');
const {createServer} = require('node:net');
const {setTimeout:wait} = require('node:timers/promises');
const assert = require('node:assert/strict');
async function main() {
  const port = createServer();
  await new Promise(resolve => port.listen(0,'127.0.0.1',resolve));
  const host = `127.0.0.1:${port.address().port}`;
  await new Promise(resolve => port.close(resolve));
  const dir = mkdtempSync(join(tmpdir(),'postmaster-web-'));
  const env = {...process.env, PM_DATA:dir, PM_ADMIN_ADDR:host, PM_HOSTNAME:'mail.example.test',
    PM_GATEWAY_IP:'', PM_OUTBOUND:'gateway', PM_SMTP_CONFIG:'', PM_MODE:'direct'};
  for(const name of ['LMTP','IMAPS','SMTPS','SUBMISSION']) env['PM_'+name]='127.0.0.1:0';
  const proc=spawn('./bin/postmaster-v2',['serve'],{env,stdio:'ignore'});
  let browser;
  try {
    browser=await chromium.launch({channel:'chrome',headless:true});
    const page=await browser.newPage({ignoreHTTPSErrors:true});
    const errors=[]; page.on('pageerror',e=>errors.push(e.message));
    page.setDefaultTimeout(10000);
    const token=join(dir,'admin.token');
    for(let i=0; i<100 && !existsSync(token);i++) await wait(50);
    await page.goto('https://'+host);
    const password=randomBytes(16).toString('hex');
    for(const [id,value] of Object.entries({token:readFileSync(token,'utf8').trim(),username:'operator',adminPass:password,
      confirmPass:password,firstAddress:'sales@example.test',firstPassword:randomBytes(16).toString('hex')})) await page.fill('#'+id,value);
    await page.click('#enter');
    async function edit(label,field,value) {
      await page.locator('#rows').getByRole('button',{name:label,exact:true}).click();
      if(field) await page.fill(field,value);
      await page.click('#save');
      await page.locator('#editor').waitFor({state:'hidden'});
    }
    const alias='team@example.test';
    await edit('添加别名','#alias',alias);
    await page.locator('.alias').waitFor();
    await page.fill('#search','team@');assert.equal(await page.locator('#rows tr').count(),1);
    await page.fill('#search','');
    await edit('调整容量','#quota','12');await page.locator('progress').waitFor();
    await edit('停用');await page.locator('.badge.off').waitFor();
    await edit('启用');await page.locator('.badge.off').waitFor({state:'detached'});
    await edit('移除别名 '+alias);await page.locator('.alias').waitFor({state:'detached'});
    await page.click('#audit summary');assert.match(await page.innerText('#history'),/移除别名/);
    await page.click('#logout');await page.locator('#login').waitFor();
    assert.equal(await page.locator('#history tr').count(),0);assert.deepEqual(errors,[]);
    console.log('PASS Chrome setup, alias search/removal, quota, disable/enable, audit and logout');
  } finally {
    await browser?.close();
    if(proc.exitCode===null){const stopped=new Promise(resolve=>proc.once('exit',resolve));proc.kill();await stopped;}
    rmSync(dir,{recursive:true,force:true});
  }
}
main().catch(e=>{console.error(e);process.exitCode=1});
