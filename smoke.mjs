import assert from 'node:assert/strict'
import { execFileSync, spawn } from 'node:child_process'
import { randomBytes } from 'node:crypto'
import { mkdir, mkdtemp, readFile, realpath, rm, symlink, writeFile } from 'node:fs/promises'
import { createServer } from 'node:http'
import { tmpdir } from 'node:os'
import { join } from 'node:path'

const fixture = await realpath(await mkdtemp(join(tmpdir(), 'ollupi-srt-smoke-')))
const work = join(fixture, 'work')
const outside = join(fixture, 'outside.txt')
const config = join(fixture, 'runner.json')
const binary = join(fixture, 'runner')
const token = randomBytes(32).toString('hex')
let server
let engine
const networkProbe = createServer((_req, res) => res.end('network-fixture'))
await new Promise(resolve => networkProbe.listen(0, '127.0.0.1', resolve))
try {
  await mkdir(work)
  await writeFile(join(work, 'hello.txt'), 'workspace-fixture\n')
  await writeFile(outside, 'private-fixture\n')
  await symlink(outside, join(work, 'outside.txt'))
  await writeFile(config, JSON.stringify({
    port: 0, workspace: work, denyRead: [outside], manageWorkspaces: true, allowTerminal: true,
    jobs: {
      smoke: ['/bin/echo', 'sandbox-ok'],
      read: ['/bin/cat', join(work, 'hello.txt')],
      denied: ['/bin/cat', outside],
      network: ['/usr/bin/curl', '--max-time', '2', 'http://127.0.0.1:' + networkProbe.address().port],
      cancel: ['/bin/sh', '-c', '/bin/sleep 60 & echo $! > child.pid; wait'],
    },
  }))
  execFileSync('go', ['build', '-o', binary, '.'], { stdio: 'inherit' })
  server = spawn(binary, [config], {
    env: { ...process.env, OLLUPI_SANDBOX_TOKEN: token }, stdio: ['ignore', 'pipe', 'inherit'],
  })
  const port = await new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error('startup timed out')), 5000)
    server.stdout.once('data', (chunk) => {
      clearTimeout(timer)
      const match = String(chunk).match(/127\.0\.0\.1:(\d+)/)
      if (match) resolve(match[1])
      else reject(new Error('could not find listening port'))
    })
    server.once('exit', () => { clearTimeout(timer); reject(new Error('runner exited')) })
  })
  const call = (path, method = 'GET') => fetch('http://127.0.0.1:' + port + path, {
    method, headers: { Authorization: 'Bearer ' + token }, signal: AbortSignal.timeout(8000),
  })
  assert.equal((await fetch('http://127.0.0.1:' + port + '/health')).status, 401)
  assert.equal((await call('/health')).status, 200)
  const read = await (await call('/v1/jobs/read', 'POST')).json()
  assert.equal(read.exitCode, 0, read.stderr ?? JSON.stringify(read))
  const file = await (await call('/v1/file?path=hello.txt')).json()
  assert.match(file.stdout, /workspace-fixture/)
  assert.equal((await call('/v1/file?path=../outside.txt')).status, 404)
  assert.equal((await call('/v1/file?path=outside.txt')).status, 404)
  assert.equal((await call('/v1/jobs/unknown', 'POST')).status, 404)
  const job = await (await call('/v1/jobs/smoke', 'POST')).json()
  assert.equal(job.exitCode, 0, job.stderr)
  assert.match(job.stdout, /sandbox-ok/)
  const denied = await (await call('/v1/jobs/denied', 'POST')).json()
  assert.notEqual(denied.exitCode, 0)
  assert.doesNotMatch(denied.stdout, /private-fixture/)
  const network = await (await call('/v1/jobs/network', 'POST')).json()
  assert.notEqual(network.exitCode, 0)
  assert.doesNotMatch(network.stdout, /network-fixture/)
  const abort = new AbortController()
  const pending = fetch('http://127.0.0.1:' + port + '/v1/jobs/cancel', {
    method: 'POST', headers: { Authorization: 'Bearer ' + token }, signal: abort.signal,
  }).catch(error => error)
  const delay = () => new Promise(resolve => setTimeout(resolve, 50))
  let pid
  for (let i = 0; i < 100 && !pid; i++) {
    pid = Number(await readFile(join(work, 'child.pid'), 'utf8').catch(() => ''))
    if (!pid) await delay()
  }
  assert.ok(pid > 0, 'fixture child did not start')
  process.kill(pid, 0)
  abort.abort()
  assert.equal((await pending).name, 'AbortError')
  let gone = false
  for (let i = 0; i < 100 && !gone; i++) {
    try { process.kill(pid, 0) } catch (error) { gone = error.code === 'ESRCH' }
    if (!gone) await delay()
  }
  assert.ok(gone, 'fixture child survived cancellation')
  let idle = false
  for (let i = 0; i < 100 && !idle; i++) {
    const response = await call('/v1/file?path=hello.txt')
    await response.text()
    idle = response.status === 200
    if (!idle) {
      assert.equal(response.status, 409)
      await delay()
    }
  }
  assert.ok(idle, 'runner did not accept new work after cancellation')
  console.log('Passed authentication, file boundaries, Go Seatbelt execution, loopback network denial and cancellation')
  if (process.env.TEST_OLLUPI_PROVIDER === '1') {
    const go = spawn('go', ['test', '-count=1', './sandbox/macrunner', '-run', '^TestLive(Workspace)?Runner$'], {
      cwd: new URL('../Ollupi', import.meta.url),
      env: {
        ...process.env, OLLUPI_MAC_WORKSPACE_TEST: '1',
        OLLUPI_MAC_SANDBOX_URL: 'http://127.0.0.1:' + port, OLLUPI_MAC_SANDBOX_TOKEN: token,
      },
      stdio: 'inherit',
    })
    assert.equal(await new Promise((resolve, reject) => {
      go.once('error', reject)
      go.once('exit', resolve)
    }), 0)
    const engineBinary = join(fixture, 'ollupi')
    execFileSync('go', ['build', '-tags', 'sqlite_fts5', '-o', engineBinary, './cmd/ollupi'], {
      cwd: new URL('../Ollupi', import.meta.url), stdio: 'inherit',
      env: { ...process.env, GOWORK: 'off' },
    })
    engine = spawn(engineBinary, ['serve', '--home', join(fixture, 'engine-home'), '--listen', '127.0.0.1:0'], {
      env: {
        ...process.env, SANDBOX_API_URL: '',
        OLLUPI_MAC_SANDBOX_URL: 'http://127.0.0.1:' + port,
        OLLUPI_MAC_SANDBOX_TOKEN: token,
        OLLUPI_MAC_SANDBOX_MODE: 'workspace',
        OLLUPI_GATEWAY_TOKEN: randomBytes(32).toString('hex'),
        OLLUPI_OPERATOR_TOKEN: randomBytes(32).toString('hex'),
      }, stdio: ['ignore', 'ignore', 'pipe'],
    })
    const address = await new Promise((resolve, reject) => {
      let output = ''
      const timer = setTimeout(() => reject(new Error('Ollupi startup timed out')), 5000)
      engine.stderr.on('data', (chunk) => {
        output += chunk
        const match = output.match(/ws:\/\/(127\.0\.0\.1:[1-9]\d*)\//)
        if (match) { clearTimeout(timer); resolve(match[1]) }
      })
      engine.once('exit', (code) => {
        clearTimeout(timer)
        reject(new Error('Ollupi exited: ' + code + '\n' + output))
      })
    })
    assert.equal((await fetch('http://' + address + '/healthz', { signal: AbortSignal.timeout(3000) })).status, 200)
    console.log('Passed protocol-only Ollupi startup with a managed Mac runner')
  }
} finally {
  networkProbe.close()
  if (engine && engine.exitCode === null && engine.signalCode === null) {
    const exited = new Promise(resolve => engine.once('exit', resolve))
    engine.kill()
    await exited
  }
  server?.kill()
  await rm(fixture, { recursive: true, force: true })
}
