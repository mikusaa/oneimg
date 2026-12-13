import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import { safeRedirect } from '../../src/components/auth/auth'

describe('safeRedirect', () => {
  it('allows valid same-origin paths', () => {
    assert.equal(safeRedirect('/gallery'), '/gallery')
    assert.equal(safeRedirect('/settings?tab=1'), '/settings?tab=1')
    assert.equal(safeRedirect('/'), '/')
    assert.equal(safeRedirect('/gallery?q=hello#top'), '/gallery?q=hello#top')
  })

  it('rejects protocol-relative, backslash, control-char, and external redirects', () => {
    const unsafeInputs: unknown[] = [
      '//evil.com',
      '/\\evil.com',
      '/%09/evil.com',
      '/\t/evil.com',
      '/\r\n/evil.com',
      '/%2f/evil.com',
      '/%5c/evil.com',
      'https://evil.com',
      'javascript:alert(1)',
      '',
      '   ',
      null,
      undefined,
      '/login',
      '/login?redirect=/gallery',
      '/register',
    ]

    for (const input of unsafeInputs) {
      assert.equal(safeRedirect(input), '/', `expected safeRedirect(${JSON.stringify(input)}) to return '/'`)
    }
  })
})
