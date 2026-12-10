import assert from 'node:assert/strict'
import test from 'node:test'
import {
  decryptSecret,
  encryptSecret,
  hashPassword,
  openEdgeCtrlEnvelope,
  openEdgeEgressTicket,
  openEdgePlaybackTicket,
  sealEdgeCtrlEnvelope,
  sealEdgeEgressTicket,
  sealEdgePlaybackTicket,
  signJwt,
  verifyJwt,
  verifyPassword,
} from '../src/crypto.ts'

test('PBKDF2 password hashing and verification', async () => {
  const hash = await hashPassword('s3cr3t-pass!')
  assert.ok(hash.startsWith('pbkdf2:100000:'))
  assert.equal(await verifyPassword('s3cr3t-pass!', hash), true)
  assert.equal(await verifyPassword('wrong-pass', hash), false)
})

test('HS256 JWT sign, verify, and reject tampered token', async () => {
  const secret = 'super-secret-jwt-key-123456'
  const token = await signJwt({ sub: 'admin', role: 'admin', exp: Math.floor(Date.now() / 1000) + 300 }, secret)
  const claims = await verifyJwt(token, secret)
  assert.equal(claims?.sub, 'admin')
  assert.equal(claims?.role, 'admin')
  assert.equal(await verifyJwt(token + 'x', secret), null)
  assert.equal(await verifyJwt(token, 'other-secret-key-123456'), null)
})

test('AES-256-GCM secret encryption and Go-compatible edge tickets round-trip', async () => {
  const masterSecret = 'master-secret-key-000111222'
  const cipher = await encryptSecret('my-emby-password', masterSecret)
  assert.ok(cipher.startsWith('v1:'))
  assert.equal(await decryptSecret(cipher, masterSecret), 'my-emby-password')

  const edgeToken = 'edge-node-token-abcdef'
  const exp = Math.floor(Date.now() / 1000) + 120

  const egressSealed = await sealEdgeEgressTicket(edgeToken, { n: 5, t: 'https://emby.example/Items', h: 'emby.example', exp })
  const egressOpened = await openEdgeEgressTicket(edgeToken, egressSealed)
  assert.equal(egressOpened.v, 1)
  assert.equal(egressOpened.n, 5)
  assert.equal(egressOpened.t, 'https://emby.example/Items')

  const pbSealed = await sealEdgePlaybackTicket(edgeToken, { n: 5, s: 2, u: 9, t: 'https://emby.example/Videos/1/stream.mp4', fr: true, exp })
  const pbOpened = await openEdgePlaybackTicket(edgeToken, pbSealed)
  assert.equal(pbOpened.s, 2)
  assert.equal(pbOpened.u, 9)
  assert.equal(pbOpened.fr, true)

  const ctrlSealed = await sealEdgeCtrlEnvelope(edgeToken, { n: 5, a: 'probe_isp', exp })
  const ctrlOpened = await openEdgeCtrlEnvelope(edgeToken, ctrlSealed)
  assert.equal(ctrlOpened.a, 'probe_isp')
  await assert.rejects(() => openEdgeCtrlEnvelope('wrong-token', ctrlSealed))
})
