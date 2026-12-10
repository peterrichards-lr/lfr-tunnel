import { test, expect } from './utils/fixtures';
import { getMagicLinkToken, clearMailpit } from './utils/mailpit';
import { V2 } from './utils/portal';

/**
 * The Reserved Subdomains card on Portal V2's System Settings page (#2669).
 *
 * tests/e2e/server-config.yaml sets reserved_subdomains: to the built-in list minus `blog`,
 * plus `e2e-reserved`, so one stack shows every case the card distinguishes:
 *   - `memory` is built-in and kept       -> muted
 *   - `e2e-reserved` is added by config   -> normal text colour
 *   - `blog` is built-in but left out     -> struck through, under the claimable warning
 */
test.describe('Portal V2 Reserved Subdomains card', () => {
  const adminEmail = 'admin@lfr-demo.local'; // From tests/e2e/server-config.yaml

  test.beforeEach(async ({ page }) => {
    await clearMailpit();
    await page.goto(`${V2}/`);
    await page.fill('#email-input', adminEmail);
    await page.click('button[type="submit"]');
    await expect(page.locator('text=Magic link sent')).toBeVisible();

    const token = await getMagicLinkToken(adminEmail);
    await page.goto(`${V2}/login?token=${token}`);
    await page.waitForURL(`**${V2}/dashboard`);
  });

  test('shows where each reserved name comes from', async ({ page }) => {
    await page.goto(`${V2}/admin/settings`);
    const card = page.locator('[data-testid="reserved-subdomains-card"]');
    const names = card.locator('[data-testid="reserved-names"]');

    // Present first (e2e skill §3): the list rendered, so the checks below are not vacuous.
    const configured = names.locator('li', { hasText: /^e2e-reserved$/ });
    const builtIn = names.locator('li', { hasText: /^memory$/ });
    await expect(configured).toBeVisible();
    await expect(builtIn).toBeVisible();

    await expect(card.locator('[data-testid="reserved-source"]')).toContainText(
      'reserved_subdomains',
    );
    await expect(configured).toHaveAttribute('data-source', 'config');
    await expect(builtIn).toHaveAttribute('data-source', 'built-in');

    // The point of the card: the two must not look the same.
    const colour = (l: typeof configured) =>
      l.evaluate((el) => getComputedStyle(el).color);
    expect(await colour(configured)).not.toBe(await colour(builtIn));

    // A built-in name the configured list left out is not in the reserved list, and is shown
    // as claimable instead.
    await expect(names.locator('li', { hasText: /^blog$/ })).toHaveCount(0);
    const leftOut = card.locator('[data-testid="reserved-left-out"] li', {
      hasText: /^blog$/,
    });
    await expect(leftOut).toBeVisible();
    expect(
      await leftOut.evaluate((el) => getComputedStyle(el).textDecorationLine),
    ).toContain('line-through');
  });
});
