// Run from the repository root with Playwright and local Chrome installed.
const {chromium} = require('playwright');
const {spawn} = require('node:child_process');
const {randomBytes} = require('node:crypto');
const {mkdtempSync, writeFileSync, readFileSync, rmSync, existsSync} = require('node:fs');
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
  const config = mkdtempSync(join(tmpdir(),'postmaster-config-'));
  const env = {...process.env, PM_DATA:dir, PM_STATUS_DIR:dir, PM_ADMIN_ADDR:host, PM_HOSTNAME:'mail.example.test',
    PM_GATEWAY_IP:'', PM_OUTBOUND:'managed', PM_SMTP_CONFIG:join(config,'relay.json'), PM_MODE:'direct'};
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
    await page.locator('#metrics strong').first().waitFor();
    assert.match(await page.innerText('#metrics'),/未收到有效快照/);
    await page.click('#smtpPanel summary');
    await page.fill('#smtpHost','127.0.0.1');await page.fill('#smtpUser','fixture');
    await page.fill('#smtpPassword',randomBytes(16).toString('hex'));
    await page.click('#smtpSave');await page.getByText('请至少选择一个发件邮箱。').waitFor();
    await page.check('#senders input');await page.click('#smtpSave');
    await page.getByText(/本次未更改配置/).waitFor();
    assert.equal(await page.inputValue('#smtpPassword'),'');
    assert.equal(existsSync(join(config,'relay.json')),false);
    const settings = await page.evaluate(async()=>await (await fetch('/api/v2/settings/smtp')).json());
    assert.equal(settings.editable,true);assert.equal('password' in settings,false);
    assert.equal(await page.evaluate(async revision=>(await fetch('/api/v2/settings/smtp',{
      method:'PUT',headers:{'X-Postmaster':'1','Content-Type':'application/json'},
      body:JSON.stringify({revision,password:'dummy',settings:{host:'smtp.example.test',port:465,username:'fixture',senders:['unknown@example.test']}})
    })).status,settings.revision),400);
    await page.click('#smtpPanel summary');
    const status = {mode:'pull',at:Math.floor(Date.now()/1000),pending:1,quarantine:1,recent:[{number:18,state:'quarantine',attempts:3,created:1800000000}]};
    const snapshot = join(dir,'ingress-status.json');
    writeFileSync(snapshot,JSON.stringify(status));
    await page.click('#refresh'); await page.getByText('R2 主动拉取',{exact:true}).waitFor();
    assert.match(await page.innerText('#metrics'),/等待首次扫描/);
    assert.equal(await page.locator('#probe').isVisible(),false);
    status.pull = {routes:1,failed:1,incomplete:0,at:0,retained:0};
    writeFileSync(snapshot,JSON.stringify(status));
    await page.click('#refresh');await page.getByText(/1 个入口列举失败/).waitFor();
    status.pull = {routes:1,failed:0,incomplete:0,at:status.at,retained:2};
    writeFileSync(snapshot,JSON.stringify(status));
    await page.click('#refresh');await page.getByText('R2 未确认对象',{exact:true}).waitFor();
    await page.click('#deliveries summary');assert.match(await page.innerText('#jobs'),/#18/);
    writeFileSync(snapshot,JSON.stringify({...status,at:status.at-90}));
    await page.click('#refresh');await page.getByText('快照已过期',{exact:true}).waitFor();
    assert.equal(await page.locator('#jobs tr').count(),0);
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
    console.log('PASS Chrome setup, SMTP settings validation, alias search/removal, quota, disable/enable, audit and logout');
  } finally {
    await browser?.close();
    if(proc.exitCode===null){const stopped=new Promise(resolve=>proc.once('exit',resolve));proc.kill();await stopped;}
    rmSync(config,{recursive:true,force:true});
    rmSync(dir,{recursive:true,force:true});
  }
}
main().catch(e=>{console.error(e);process.exitCode=1});
