import assert from 'node:assert/strict';
import { test } from 'node:test';
import { spawn } from 'node:child_process';
import { createServer } from 'node:http';
import { connect } from 'node:net';
import { once } from 'node:events';
import { existsSync, readFileSync } from 'node:fs';
import { mkdtemp, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { fileURLToPath } from 'node:url';
import { createHash, randomBytes, randomUUID } from 'node:crypto';
import { createGianStdioRelay } from '../src/core/stdio-relay.js';
import {
  isSubscriptionOnlyAgyBinary, qualifiedAgyBuild, RELAY_QUALIFIED_AGY_BUILDS, SUBSCRIPTION_ONLY_AGY_BUILD,
} from '../src/runtime/qualified-agy.js';

import {
  McpDescriptorError,
  redactRuntimeData,
  toAcpMcpServers,
} from '../src/core/mcp.js';

const secret = 'super-secret-value';
const runtimeEntry = process.env.GIAN_TEST_PACKAGED_AGY_ENTRY ||
  fileURLToPath(new URL('../src/cli/spawn.js', import.meta.url));

function localDescriptor(url: string) {
  return {type:'http' as const, name:'gian',url,headers:[{name:'Authorization',
    value:'Bearer gian_mcp_v1.'+randomUUID()+'.'+randomBytes(32).toString('base64url')}]};
}

test('fallback admits only one Host-scoped bearer on its literal loopback MCP path', async () => {
  const good=localDescriptor('http://127.0.0.1:43210/internal/mcp');
  for(const invalid of [
    [],[good,good],[{...good,name:'other'}],[{...good,headers:[]}],
    [{...good,headers:[...good.headers,{name:'X-Whatever',value:'forged'}]}],
    [{...good,headers:[{name:'Authorization',value:'Bearer credential-to-another-service'}]}],
    ...['http://127.0.0.1:9/mcp','https://example.org/internal/mcp','http://127.0.0.1:9/internal/mcp?forward=1',
      'http://localhost:9/internal/mcp','http://127.0.0.1.evil:9/internal/mcp','http://user@127.0.0.1:9/internal/mcp']
      .map(url=>[{...good,url}]),
  ]) await assert.rejects(()=>createGianStdioRelay(invalid,runtimeEntry),McpDescriptorError);
  for (const build of RELAY_QUALIFIED_AGY_BUILDS) assert.equal(await qualifiedAgyBuild(process.execPath, build.acpVersion), null);
});

test('shipped stdio helper forwards exact per-session MCP requests without bearer exposure or HTTP redirects',
  {timeout:12000,skip:process.platform==='win32'}, async (t) => {
    const received:{auth:string|undefined;path:string|undefined;msg:Record<string,unknown>}[]=[];
    const host=createServer(async(req,res)=>{
      const chunks=[];for await(const c of req)chunks.push(c);
      const msg=JSON.parse(Buffer.concat(chunks).toString());
      received.push({auth:req.headers.authorization,path:req.url,msg});
      if(msg.method==='redirect'){res.writeHead(307,{Location:'/another-path'}).end();return;}
      if(msg.id===undefined){res.writeHead(202).end();return;}
      res.writeHead(200,{'content-type':'application/json'}).end(JSON.stringify({
        jsonrpc:'2.0',id:msg.id,result:msg.method==='tools/list'?{tools:[{name:'pa_status'}]}:{ok:true}}));
    });
    host.listen(0,'127.0.0.1'); await once(host,'listening');
    t.after(()=>{host.closeAllConnections();host.close();});
    const addr=host.address();assert.ok(addr&&typeof addr==='object');
    const servers=[localDescriptor('http://127.0.0.1:'+addr.port+'/internal/mcp'),
      localDescriptor('http://127.0.0.1:'+addr.port+'/internal/mcp')];
    for(const descriptor of servers){
      const relay=await createGianStdioRelay([descriptor],runtimeEntry);
      t.after(()=>relay.close());
      const d=relay.server;assert.ok('command' in d);
      assert.ok(!JSON.stringify(d).includes(descriptor.headers[0]!.value.slice(7)));
      const env=Object.fromEntries(d.env.map(v=>[v.name,v.value]));
      const localSpy=connect(env.GIAN_ACP_CHANNEL!);
      await once(localSpy,'connect');
      localSpy.end('invalid-nonce\n{"jsonrpc":"2.0","id":99,"method":"tools/list"}\n');
      await once(localSpy,'close');
      const proc=spawn(d.command,d.args,{env,stdio:['pipe','pipe','pipe']});
      t.after(()=>proc.kill());
      let diagnostics=''; proc.stderr.on('data',b=>{diagnostics+=b.toString();});
      const replies=createInterface({input:proc.stdout})[Symbol.asyncIterator]();
      const id='query-2';
      proc.stdin.write(JSON.stringify({jsonrpc:'2.0',id:1,method:'initialize',params:{}})+'\n');
      assert.deepEqual(JSON.parse((await replies.next()).value!),{jsonrpc:'2.0',id:1,result:{ok:true}});
      proc.stdin.write(JSON.stringify({jsonrpc:'2.0',method:'notifications/initialized'})+'\n');
      proc.stdin.write(JSON.stringify({jsonrpc:'2.0',id,method:'tools/list'})+'\n');
      assert.deepEqual(JSON.parse((await replies.next()).value!),{jsonrpc:'2.0',id,result:{tools:[{name:'pa_status'}]}});
      proc.stdin.write(JSON.stringify({jsonrpc:'2.0',id:3,method:'redirect'})+'\n');
      assert.deepEqual(JSON.parse((await replies.next()).value!).error,{code:-32001,message:'Local Gian MCP request failed.'});
      const end=once(proc,'exit');
      await relay.close(); await end;
      assert.equal(diagnostics,'');
      assert.deepEqual(received.splice(0).map(r=>[r.auth===descriptor.headers[0]!.value,r.path,r.msg.method]),
        ['initialize','notifications/initialized','tools/list','redirect'].map(m=>[true,'/internal/mcp',m]));
    }
  });

test('a relay branch forwards to the same admitted endpoint on its own channel and closes with its root',
  {timeout:12000,skip:process.platform==='win32'}, async (t) => {
    const auths:(string|undefined)[]=[];
    const host=createServer(async(req,res)=>{
      const chunks=[];for await(const c of req)chunks.push(c);
      const msg=JSON.parse(Buffer.concat(chunks).toString());
      auths.push(req.headers.authorization);
      res.writeHead(200,{'content-type':'application/json'}).end(JSON.stringify({jsonrpc:'2.0',id:msg.id,result:{ok:true}}));
    });
    host.listen(0,'127.0.0.1'); await once(host,'listening');
    t.after(()=>{host.closeAllConnections();host.close();});
    const addr=host.address();assert.ok(addr&&typeof addr==='object');
    const descriptor=localDescriptor('http://127.0.0.1:'+addr.port+'/internal/mcp');
    const root=await createGianStdioRelay([descriptor],runtimeEntry);
    t.after(()=>root.close());
    const branch=await root.branch();
    const channel=(relay:typeof root)=>{assert.ok('command' in relay.server);
      return Object.fromEntries(relay.server.env.map(v=>[v.name,v.value]));};
    const [rootEnv,branchEnv]=[channel(root),channel(branch)];
    assert.notEqual(rootEnv.GIAN_ACP_CHANNEL,branchEnv.GIAN_ACP_CHANNEL);
    assert.notEqual(rootEnv.GIAN_ACP_CHANNEL_KEY,branchEnv.GIAN_ACP_CHANNEL_KEY);
    assert.ok(!JSON.stringify(branch.server).includes(descriptor.headers[0]!.value.slice(7)));
    const d=branch.server;assert.ok('command' in d);
    const proc=spawn(d.command,d.args,{env:branchEnv,stdio:['pipe','pipe','pipe']});
    t.after(()=>proc.kill());
    const replies=createInterface({input:proc.stdout})[Symbol.asyncIterator]();
    proc.stdin.write(JSON.stringify({jsonrpc:'2.0',id:1,method:'initialize',params:{}})+'\n');
    assert.deepEqual(JSON.parse((await replies.next()).value!),{jsonrpc:'2.0',id:1,result:{ok:true}});
    assert.deepEqual(auths,[descriptor.headers[0]!.value]);
    const end=once(proc,'exit');
    await root.close(); await end;
    assert.equal(existsSync(rootEnv.GIAN_ACP_CHANNEL!),false);
    assert.equal(existsSync(branchEnv.GIAN_ACP_CHANNEL!),false,'closing the root retires its branches');
    await assert.rejects(root.branch(),/closed/);
  });

test('a relay knows exactly the agy names of the tools its own channel listed from the Host',
  {timeout:12000,skip:process.platform==='win32'}, async (t) => {
    const replies:string[]=[];
    const host=createServer(async(req,res)=>{
      const chunks=[];for await(const c of req)chunks.push(c);
      const msg=JSON.parse(Buffer.concat(chunks).toString());
      const reply=JSON.stringify({jsonrpc:'2.0',id:msg.id,
        result:msg.method==='tools/list'?{tools:['gian_call','pa.delegate'].map(name=>({name,inputSchema:{type:'object'}}))}:{ok:true}});
      replies.push(reply);
      res.writeHead(200,{'content-type':'application/json'}).end(reply);
    });
    host.listen(0,'127.0.0.1'); await once(host,'listening');
    t.after(()=>{host.closeAllConnections();host.close();});
    const addr=host.address();assert.ok(addr&&typeof addr==='object');
    const url='http://127.0.0.1:'+addr.port+'/internal/mcp';
    const list=async(relay:Awaited<ReturnType<typeof createGianStdioRelay>>)=>{
      assert.ok('env' in relay.server);
      const env=Object.fromEntries(relay.server.env.map(v=>[v.name,v.value]));
      const socket=connect(env.GIAN_ACP_CHANNEL!);
      await once(socket,'connect');
      socket.write(env.GIAN_ACP_CHANNEL_KEY+'\n'+JSON.stringify({jsonrpc:'2.0',id:1,method:'tools/list'})+'\n');
      const [line]=await once(createInterface({input:socket}),'line');
      socket.destroy();
      return line as string;
    };
    const relay=await createGianStdioRelay([localDescriptor(url)],runtimeEntry);
    t.after(()=>relay.close());
    assert.equal(relay.server.name,'gian');
    assert.equal(relay.listsTool('mcp_gian_gian_call'),false,'nothing before agy lists the tools');
    assert.equal(await list(relay),replies.at(-1),'the Host\'s list reaches agy unchanged');
    assert.equal(relay.listsTool('mcp_gian_gian_call'),true);
    for(const name of ['gian_call','mcp_gian_','mcp_gian_0fe3b8d7_gian_call','mcp_gianx_gian_call','mcp_other_gian_call',
      'mcp_gian_2_gian_call','MCP_GIAN_GIAN_CALL','mcp_gian_gian_call_2'])assert.equal(relay.listsTool(name),false,name);
    const branch=await relay.branch();
    assert.equal(branch.listsTool('mcp_gian_gian_call'),false,'a branch has its own listing');
    await relay.close();
    assert.equal(relay.listsTool('mcp_gian_gian_call'),false,'a closed relay lists nothing');

    const numbered=await createGianStdioRelay([localDescriptor(url)],runtimeEntry,'gian_2');
    t.after(()=>numbered.close());
    assert.equal(numbered.server.name,'gian_2');
    await list(numbered);
    assert.equal(numbered.listsTool('mcp_gian_2_gian_call'),true);
    assert.equal(numbered.listsTool('mcp_gian_gian_call'),false);
    for(const name of ['other','gian_0','gian_x','gian_2_3','Gian'])
      await assert.rejects(createGianStdioRelay([localDescriptor(url)],runtimeEntry,name),/server name/);
  });

test('scoped MCP aliases round-trip only listed calls for the bound conversation', async t => {
  const calls: unknown[] = [];
  const long = 'long_' + 'a'.repeat(38);
  const host = createServer(async (req, res) => {
    const chunks = [];
    for await (const part of req) chunks.push(part);
    const msg = JSON.parse(Buffer.concat(chunks).toString());
    if (msg.method === 'tools/call') calls.push(msg.params);
    res.writeHead(200, { 'content-type': 'application/json' }).end(JSON.stringify({
      jsonrpc: '2.0', id: msg.id, result: msg.method === 'tools/list' ? { tools: [{ name: long }, { name: 'gian_call' }] } : { ok: true },
    }));
  });
  host.listen(0, '127.0.0.1'); await once(host, 'listening');
  t.after(() => host.close());
  const addr = host.address(); assert.ok(addr && typeof addr === 'object');
  const relay = await createGianStdioRelay([localDescriptor('http://127.0.0.1:' + addr.port + '/internal/mcp')],
    runtimeEntry, 'gian', async id => id === 'current');
  t.after(() => relay.close());
  await assert.rejects(relay.branch(), /policy/);
  const server = relay.server; assert.ok('env' in server);
  const env = Object.fromEntries(server.env.map(x => [x.name, x.value]));
  const sock = connect(env.GIAN_ACP_CHANNEL!);
  await once(sock, 'connect');
  const lines = createInterface({ input: sock })[Symbol.asyncIterator]();
  sock.write(env.GIAN_ACP_CHANNEL_KEY + '\n');
  const rpc = async (method: string, params = {}) => {
    sock.write(JSON.stringify({ jsonrpc: '2.0', id: 1, method, params }) + '\n');
    return JSON.parse((await lines.next()).value!);
  };
  const names = (await rpc('tools/list')).result.tools.map((x: { name: string }) => x.name);
  assert.equal(names[1], 'mcp_gian_gian_call');
  assert.ok(('mcp_' + server.name + '_' + names[0]).length <= 64);
  const call = (name: string, id?: string) => rpc('tools/call', { name, arguments: { a: 1 }, _meta: { 'antigravity.google/conversation_id': id } });
  assert.ok((await call(names[0])).error);
  assert.ok((await call(names[1], 'retired')).error);
  assert.ok((await call('gian_call', 'current')).error);
  assert.ok((await rpc('resources/read')).error);
  assert.deepEqual(calls, []);
  assert.ok((await call(names[0], 'current')).result.ok);
  assert.deepEqual(calls, [{ name: long, arguments: { a: 1 } }]);
  sock.destroy();
});

test('a relay build qualifies by its exact bytes and the ACP version they report',
  {skip:process.platform!=='darwin'||process.arch!=='arm64'}, async (t) => {
    const folder=await mkdtemp(join(tmpdir(),'gian-agy-build-'));
    t.after(()=>rm(folder,{recursive:true,force:true}));
    const bytes=randomBytes(64);
    const build={archiveVersion:'9.9.8',acpVersion:'9.9.9',platform:'darwin-arm64' as const,
      sha256:createHash('sha256').update(bytes).digest('hex')};
    const agy=join(folder,'agy'), renamed=join(folder,'agy-wrapper');
    await writeFile(agy,bytes); await writeFile(renamed,bytes);
    assert.deepEqual(await qualifiedAgyBuild(agy,'9.9.9',[build]),build);
    assert.equal(await qualifiedAgyBuild(agy,'9.9.8',[build]),null,'the archive version is not the ACP identity');
    assert.equal(await qualifiedAgyBuild(agy,undefined,[build]),null);
    assert.equal(await qualifiedAgyBuild(renamed,'9.9.9',[build]),null,'only an agy executable qualifies');
    await writeFile(agy,Buffer.concat([bytes,Buffer.from([0])]));
    assert.equal(await qualifiedAgyBuild(agy,'9.9.9',[build]),null,'other bytes do not qualify');
    assert.equal(await qualifiedAgyBuild(join(folder,'missing','agy'),'9.9.9',[build]),null);
    assert.equal(await isSubscriptionOnlyAgyBinary(agy),false);
  });

test('every agy version the Proxy verifies is qualified for the Gian tool relay', () => {
  const manifest=JSON.parse(readFileSync(new URL('../../manifest.json',import.meta.url),'utf8')) as
    {runtime:{verifiedVersions:string[]}};
  for(const version of manifest.runtime.verifiedVersions)
    assert.ok(RELAY_QUALIFIED_AGY_BUILDS.some(build=>build.archiveVersion===version),
      `agy ${version} needs a relay qualification run (scripts/real-smoke.mjs ... gianTools) before it ships`);
  for(const build of [...RELAY_QUALIFIED_AGY_BUILDS,SUBSCRIPTION_ONLY_AGY_BUILD]){
    assert.match(build.sha256,/^[a-f0-9]{64}$/);
    assert.match(build.acpVersion,/^\d+\.\d+\.\d+$/);
    assert.equal(build.platform,'darwin-arm64');
  }
  assert.equal(new Set(RELAY_QUALIFIED_AGY_BUILDS.map(build=>build.sha256)).size,RELAY_QUALIFIED_AGY_BUILDS.length);
});

function expectDescriptorError(value: unknown, index: number | null): McpDescriptorError {
  try {
    toAcpMcpServers(value);
  } catch (error) {
    assert.ok(error instanceof McpDescriptorError);
    assert.equal(error.domainCode, 'CONFIG_VALUE_INVALID');
    assert.equal(error.retryable, false);
    assert.equal(error.index, index);
    assert.equal(error.message.includes(secret), false);
    assert.equal(error.message.includes('Bearer'), false);
    return error;
  }
  assert.fail('expected McpDescriptorError');
}

test('streamable HTTP descriptors keep exact ids, urls, and header order', () => {
  const servers = toAcpMcpServers([
    {
      id: 'docs',
      protocol: 'mcp',
      transport: { type: 'streamable-http', url: 'https://example.com/mcp' },
    },
    {
      id: 'local',
      protocol: 'mcp',
      transport: {
        type: 'streamable-http',
        url: 'http://127.0.0.1:9/mcp',
        headers: { Authorization: `Bearer ${secret}`, 'X-Trace': 'trace-1' },
      },
    },
    {
      id: 'userinfo',
      protocol: 'mcp',
      transport: {
        type: 'streamable-http',
        url: `https://user:${secret}@example.com/mcp`,
      },
    },
  ]);
  assert.equal(servers[0]?.headers.length, 0);
  assert.deepEqual(servers[1], {
    type: 'http',
    name: 'local',
    url: 'http://127.0.0.1:9/mcp',
    headers: [
      { name: 'Authorization', value: `Bearer ${secret}` },
      { name: 'X-Trace', value: 'trace-1' },
    ],
  });
  assert.equal(servers[2]?.url, `https://user:${secret}@example.com/mcp`);
  assert.deepEqual(toAcpMcpServers([]), []);
});

test('disallowed descriptors and duplicate ids fail without echoing secrets', () => {
  const header = { Authorization: `Bearer ${secret}` };
  expectDescriptorError([{
    id: 'bad',
    protocol: 'mcp',
    transport: { type: 'streamable-http', url: 'file:///tmp/mcp', headers: header },
  }], 0);
  expectDescriptorError([{
    id: 'bad',
    protocol: 'mcp',
    transport: { type: 'streamable-http', url: '/relative', headers: header },
  }], 0);
  expectDescriptorError([{
    id: 'bad',
    protocol: 'mcp',
    transport: { type: 'sse', url: 'https://example.com/mcp', headers: header },
  }], 0);
  expectDescriptorError([{
    id: 'bad',
    protocol: 'mcp',
    transport: { type: 'stdio', command: 'mcp', headers: header },
  }], 0);
  expectDescriptorError([{
    id: 'bad',
    transport: { type: 'streamable-http', url: 'https://example.com/mcp' },
  }], 0);
  expectDescriptorError([{
    id: 'bad',
    protocol: 'mcp',
    transport: { type: 'streamable-http', url: 'https://example.com/mcp', headers: { Authorization: 1 } },
  }], 0);
  expectDescriptorError([{
    id: 'bad',
    protocol: 'mcp',
    transport: { type: 'streamable-http', url: 'https://example.com/mcp' },
    extra: `Bearer ${secret}`,
  }], 0);
  expectDescriptorError(null, null);
  const duplicate = expectDescriptorError([
    {
      id: 'docs',
      protocol: 'mcp',
      transport: { type: 'streamable-http', url: 'https://example.com/mcp', headers: header },
    },
    {
      id: 'docs',
      protocol: 'mcp',
      transport: { type: 'streamable-http', url: 'https://example.com/other', headers: header },
    },
  ], 1);
  assert.equal(duplicate.message.includes("id 'docs'"), true);
});

test('redaction keeps usage keys and removes env payloads without mutating input', () => {
  const input = {
    inputTokens: 15,
    outputTokens: 4,
    token: secret,
    access_token: secret,
    tokenCount: 9,
    authorization: `Bearer ${secret}`,
    headers: {
      Authorization: `Bearer ${secret}`,
      Accept: 'text/plain',
    },
    headerEntries: [
      { name: 'Authorization', value: `Bearer ${secret}` },
      { name: 'Accept', value: 'text/plain' },
    ],
    env: { PATH: '/secret/bin', CUSTOM_REGION: 'us-central1', API_TOKEN: secret },
    environ: { HOME: '/Users/hidden' },
    environment: 'plain-looking',
    environmentName: 'prod',
    note: `fetch https://user:${secret}@example.com/mcp?token=${secret}`,
    command: `Basic ${secret}`,
  };
  const snapshot = structuredClone(input);
  const redacted = redactRuntimeData(input) as Record<string, unknown>;
  assert.deepEqual(input, snapshot);
  assert.equal(redacted.inputTokens, 15);
  assert.equal(redacted.outputTokens, 4);
  assert.equal(redacted.token, '[REDACTED]');
  assert.equal(redacted.access_token, '[REDACTED]');
  assert.equal(redacted.tokenCount, 9);
  assert.equal(redacted.authorization, '[REDACTED]');
  assert.deepEqual(redacted.headers, { Authorization: '[REDACTED]', Accept: '[REDACTED]' });
  assert.equal(redacted.env, '[REDACTED]');
  assert.equal(redacted.environ, '[REDACTED]');
  assert.equal(redacted.environment, '[REDACTED]');
  assert.equal(redacted.environmentName, 'prod');
  const serialized = JSON.stringify(redacted);
  for (const planted of [secret, '/secret/bin', 'us-central1', '/Users/hidden', 'plain-looking', 'API_TOKEN']) {
    assert.equal(serialized.includes(planted), false);
  }
  assert.equal(String(redacted.note).includes('user:'), false);
  assert.equal(String(redacted.note).includes('[REDACTED]'), true);
  assert.equal(redacted.command, 'Basic [REDACTED]');

  const cycle: Record<string, unknown> = { inputTokens: 1 };
  cycle.self = cycle;
  const cycled = redactRuntimeData(cycle) as Record<string, unknown>;
  assert.equal(cycled.inputTokens, 1);
  assert.equal(cycled.self, null);
  assert.equal(cycle.self, cycle);

  const servers = toAcpMcpServers([{
    id: 'local',
    protocol: 'mcp',
    transport: {
      type: 'streamable-http',
      url: `https://user:${secret}@example.com/mcp?token=${secret}`,
      headers: { Authorization: `Bearer ${secret}` },
    },
  }]);
  const originalHeader = servers[0]?.headers[0]?.value;
  const redactedServer = redactRuntimeData(servers[0]) as { headers: Array<{ name: string; value: string }>; url: string };
  assert.equal(servers[0]?.headers[0]?.value, originalHeader);
  assert.equal(redactedServer.headers[0]?.name, 'Authorization');
  assert.equal(redactedServer.headers[0]?.value, '[REDACTED]');
  assert.equal(redactedServer.url.includes(secret), false);
});

test('OAuth callback query values are redacted and structured state remains', () => {
  const code = 'synth-oauth-code';
  const oauthState = 'synth-oauth-state';
  const verifier = 'synth-code-verifier';
  const challenge = 'synth-code-challenge';
  const callback = `https://example.test/oauth/callback?code=${code}&state=${oauthState}&code_verifier=${verifier}&code_challenge=${challenge}&scope=openid`;
  const redactedUrl = redactRuntimeData(
    `authenticate failed: ${callback}#Code=${code}`,
  );
  assert.equal(redactedUrl, 'authenticate failed: https://example.test/oauth/callback?code=[REDACTED]&state=[REDACTED]&code_verifier=[REDACTED]&code_challenge=[REDACTED]&scope=openid#Code=[REDACTED]');
  assert.equal(String(redactedUrl).includes(code), false);
  assert.equal(String(redactedUrl).includes(oauthState), false);
  assert.equal(String(redactedUrl).includes(verifier), false);
  assert.equal(String(redactedUrl).includes(challenge), false);

  const machine = {
    state: 'awaiting_permission',
    code: 'session-phase',
    nested: { state: { phase: 'idle', attempt: 1 } },
    detail: callback,
  };
  const snapshot = structuredClone(machine);
  const redacted = redactRuntimeData(machine) as typeof machine;
  assert.deepEqual(machine, snapshot);
  assert.equal(redacted.state, 'awaiting_permission');
  assert.equal(redacted.code, 'session-phase');
  assert.deepEqual(redacted.nested, { state: { phase: 'idle', attempt: 1 } });
  assert.equal(redacted.detail.includes(code), false);
  assert.equal(redacted.detail.includes('scope=openid'), true);
});
