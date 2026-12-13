import { expect, it } from 'vitest'

import { registerFormSchema } from '../constants'

it.each([
  ['A', '12345678', false],
  ['中'.repeat(20), '中'.repeat(24), true],
  ['中'.repeat(21), '12345678', false],
  ['user', '中'.repeat(25), false],
  ['user', 'a'.repeat(65), false],
  ['user', 'a'.repeat(64), true],
  ['user', ' '.repeat(9), false],
] as const)('validates signup %s / %s', (username, password, valid) => {
  expect(
    registerFormSchema.safeParse({
      username,
      password,
      confirmPassword: password,
    }).success
  ).toBe(valid)
})
