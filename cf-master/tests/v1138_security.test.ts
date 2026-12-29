import test from 'node:test'
import assert from 'node:assert/strict'
import { isShareEmbyRequestAllowed } from '../src/proxy.ts'
import { isBlockedInternalHostname, normalizeEdgeHost, normalizeTargetUrl } from '../src/http.ts'

test('v1.13.8 CF Master share Emby security wall', () => {
  const blocked: Array<[string, string, HeadersInit?]> = [
    ['POST', '/emby/Users/uid/Password'],
    ['POST', '/Users/uid/Policy'],
    ['POST', '/System/Shutdown'],
    ['DELETE', '/emby/Items/42'],
    ['DELETE', '/emby/Devices'],
    ['PUT', '/Items/42'],
    ['GET', '/emby/Users'],
    ['GET', '/Users/Query'],
    ['GET', '/Sessions'],
    ['GET', '/System/Configuration'],
    ['GET', '/Library/VirtualFolders'],
    ['GET', '/emby/emby/System/Info'],
    ['GET', '/Items/42', { 'X-HTTP-Method-Override': 'DELETE' }],
    ['GET', '/Items/42?_method=DELETE'],
    ['GET', '/emby/Items/42%2f..%2fUsers'],
  ]
  for (const [method, rawPath, hdrs] of blocked) {
    const u = new URL(`https://cf.example${rawPath}`)
    assert.equal(
      isShareEmbyRequestAllowed(method, u.pathname, new Headers(hdrs), u.searchParams),
      false,
      `expected ${method} ${rawPath} to be blocked`,
    )
  }

  const allowed: Array<[string, string]> = [
    ['POST', '/emby/Items/42/PlaybackInfo'],
    ['POST', '/Users/uid/Items/42/PlaybackInfo'],
    ['POST', '/Sessions/Playing/Progress'],
    ['DELETE', '/emby/Videos/ActiveEncodings'],
    ['GET', '/emby/System/Info'],
    ['GET', '/emby/Users/uid/Items'],
  ]
  for (const [method, rawPath] of allowed) {
    const u = new URL(`https://cf.example${rawPath}`)
    assert.equal(
      isShareEmbyRequestAllowed(method, u.pathname, new Headers(), u.searchParams),
      true,
      `expected ${method} ${rawPath} to be allowed`,
    )
  }
})

test('v1.13.8 CF Master SSRF IPv4/IPv6/encoding hardening', () => {
  const badHosts = [
    '127.0.0.1',
    '10.0.0.1',
    '172.16.0.5',
    '192.168.1.1',
    '100.100.100.200',
    '169.254.169.254',
    'fd00:ec2::254',
    'fe80::1',
    '::ffff:127.0.0.1',
    '::ffff:169.254.169.254',
    '2130706433',
    '0x7f000001',
    '0177.0.0.1',
    'localhost',
  ]
  for (const h of badHosts) {
    assert.equal(isBlockedInternalHostname(h), true, `expected ${h} to be blocked`)
    assert.throws(() => normalizeEdgeHost(h), `normalizeEdgeHost should reject ${h}`)
  }
  assert.throws(() => normalizeTargetUrl('https://user:pass@emby.example.com'))
  assert.equal(normalizeEdgeHost('edge.example.com'), 'edge.example.com')
  assert.equal(isBlockedInternalHostname('1.1.1.1'), false)
})
