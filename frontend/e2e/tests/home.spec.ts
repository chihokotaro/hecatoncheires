import { test, expect } from '@playwright/test';
import { HomePage } from '../pages/HomePage';
import { CaseListPage } from '../pages/CaseListPage';
import { WorkspaceSwitcherPage } from '../pages/WorkspaceSwitcherPage';
import { CaseDetailPage } from '../pages/CaseDetailPage';

// The second workspace loaded by config.review.test.toml (see e2e.sh),
// alongside the primary `test` workspace — see workspace.spec.ts for the
// same pairing.
const REVIEW_WORKSPACE_ID = 'review';
const TEST_WORKSPACE_ID = 'test';
// The --no-auth user e2e.sh starts the server with; "my" open cases are the
// ones assigned to it.
const E2E_USER_ID = 'U000000000';

test.describe('Home', () => {
  test('root path renders the Home page with a workspace chooser', async ({ page }) => {
    const home = new HomePage(page);
    await home.navigate();
    expect(await home.isPageLoaded()).toBeTruthy();
    await home.waitForWorkspaceChooserLoad();
  });

  test('clicking a workspace card navigates into that workspace', async ({ page }) => {
    const home = new HomePage(page);
    await home.navigate();
    await home.waitForWorkspaceChooserLoad();

    await home.openWorkspace(TEST_WORKSPACE_ID);
    expect(page.url()).toContain(`/ws/${TEST_WORKSPACE_ID}/cases`);
  });
});

// The favorite set is per-user state on the shared E2E backend (one
// --no-auth user for the whole run), so these tests mutate state any other
// spec can observe. `serial` only fixes the order *within this describe* — it
// does not isolate them from other spec files running in parallel. Each test
// therefore restores the favorite it set, so the shared state is unchanged
// once the block finishes.
test.describe.serial('Workspace favorites', () => {
  test('favoriting a workspace moves it to the front of the chooser, and it survives a reload', async ({ page }) => {
    const home = new HomePage(page);
    await home.navigate();
    await home.waitForWorkspaceChooserLoad();

    const initialOrder = await home.workspaceCardOrder();
    expect(initialOrder).toContain(TEST_WORKSPACE_ID);
    expect(initialOrder).toContain(REVIEW_WORKSPACE_ID);

    // Favorite whichever of the two workspaces isn't already first, so the
    // assertion below is meaningful regardless of the initial ordering.
    const toFavorite = initialOrder[0] === REVIEW_WORKSPACE_ID ? TEST_WORKSPACE_ID : REVIEW_WORKSPACE_ID;
    await home.toggleFavorite(toFavorite);

    await expect.poll(() => home.isFavorite(toFavorite)).toBeTruthy();
    await expect.poll(() => home.workspaceCardOrder()).toEqual([
      toFavorite,
      ...initialOrder.filter((id) => id !== toFavorite),
    ]);

    // The favorite set is server-persisted (setFavoriteWorkspaces), not just
    // local component state, so it must still be applied after a reload.
    await page.reload();
    await home.waitForWorkspaceChooserLoad();
    expect(await home.isFavorite(toFavorite)).toBeTruthy();
    expect((await home.workspaceCardOrder())[0]).toBe(toFavorite);

    // Restore the favorite set for the specs that share this backend.
    await home.toggleFavorite(toFavorite);
    await expect.poll(() => home.isFavorite(toFavorite)).toBeFalsy();
  });

  test('a favorited workspace stays in the switcher even when it would be collapsed', async ({ page }) => {
    const home = new HomePage(page);
    const caseListPage = new CaseListPage(page);
    const switcher = new WorkspaceSwitcherPage(page);

    // Find a workspace the switcher currently hides behind the more toggle.
    await caseListPage.navigate(TEST_WORKSPACE_ID);
    await switcher.open();
    const collapsed = await switcher.visibleWorkspaceIds();
    await switcher.expand();
    const hiddenId = (await switcher.visibleWorkspaceIds()).find((id) => !collapsed.includes(id));
    expect(hiddenId).toBeTruthy();

    await home.navigate();
    await home.waitForWorkspaceChooserLoad();
    await home.toggleFavorite(hiddenId!);
    await expect.poll(() => home.isFavorite(hiddenId!)).toBeTruthy();

    // Favoriting lifts it out of the collapsed remainder: it is now rendered
    // without expanding, marked with a star, and ahead of every non-favorite.
    await caseListPage.navigate(TEST_WORKSPACE_ID);
    await switcher.open();
    const visible = await switcher.visibleWorkspaceIds();
    expect(visible).toContain(hiddenId);
    expect(await switcher.isStarred(hiddenId!)).toBeTruthy();

    const firstUnstarred = await switcher.firstUnstarredIndex();
    expect(visible.indexOf(hiddenId!)).toBeLessThan(firstUnstarred);

    // Leave the favorite set as this suite found it so later runs against a
    // long-lived backend start from the same state.
    await home.navigate();
    await home.waitForWorkspaceChooserLoad();
    await home.toggleFavorite(hiddenId!);
    await expect.poll(() => home.isFavorite(hiddenId!)).toBeFalsy();
  });
});

// `test` enables the built-in case due date ([case] due_date = true) and
// `review` does not, so together they cover every group of the ordering.
// Other specs share this backend and may add their own cases, so the
// assertions only compare the relative order of the cases created here.
test.describe('My open cases due date', () => {
  test('lists the due date first, sorts by it, and follows an edit', async ({ page }) => {
    const home = new HomePage(page);
    const caseDetailPage = new CaseDetailPage(page);
    const prefix = `Sample home case ${Date.now()}`;
    const titles = {
      overdue: `${prefix} overdue`,
      future: `${prefix} future`,
      unset: `${prefix} unset`,
      otherWorkspace: `${prefix} other workspace`,
    };

    // Seed through the API; the case form has its own tests.
    const createCase = async (workspaceId: string, input: Record<string, unknown>) => {
      const response = await page.request.post('/graphql', {
        data: {
          query: `mutation SeedHomeCase($workspaceId: String!, $input: CreateCaseInput!) {
            createCase(workspaceId: $workspaceId, input: $input) { id }
          }`,
          variables: { workspaceId, input: { assigneeIDs: [E2E_USER_ID], ...input } },
        },
      });
      await expect(response).toBeOK();
      expect((await response.json()).errors).toBeUndefined();
    };
    // Created out of order so the result cannot match the creation order.
    await createCase(REVIEW_WORKSPACE_ID, { title: titles.otherWorkspace });
    await createCase(TEST_WORKSPACE_ID, {
      title: titles.unset, fields: [{ fieldId: 'category', value: 'task' }],
    });
    await createCase(TEST_WORKSPACE_ID, {
      title: titles.future, fields: [{ fieldId: 'category', value: 'task' }], dueDate: '2030-06-30T00:00:00Z',
    });
    await createCase(TEST_WORKSPACE_ID, {
      title: titles.overdue, fields: [{ fieldId: 'category', value: 'task' }], dueDate: '2020-01-15T00:00:00Z',
    });

    const ours = async () => (await home.openCaseTitles()).filter((t) => t.startsWith(prefix));

    await home.navigate();
    await home.waitForOpenCaseRows();
    expect(await ours()).toEqual([titles.overdue, titles.future, titles.unset, titles.otherWorkspace]);

    await expect(home.openCaseDueCell(titles.overdue)).toHaveText(/\d+d overdue/);
    await expect(home.openCaseDueCell(titles.future)).toHaveText('06/30');
    await expect(home.openCaseDueCell(titles.unset)).toHaveText('No due date');
    // A workspace without due dates shows a dash, not "No due date".
    await expect(home.openCaseDueCell(titles.otherWorkspace)).toHaveText('—');

    // Give the unset case a due date earlier than the future one from its
    // case page; Home picks the new order up after a reload.
    await home.openCase(titles.unset);
    expect(await caseDetailPage.isPageLoaded()).toBeTruthy();
    await page.getByTestId('case-due-date').click();
    const updated = page.waitForResponse((r) =>
      r.url().includes('/graphql') && r.request().postDataJSON?.()?.operationName === 'UpdateCase');
    const input = page.getByTestId('case-due-date-input');
    await input.fill('2029-03-10');
    await input.blur();
    expect((await updated).ok()).toBeTruthy();

    await home.navigate();
    await home.waitForOpenCaseRows();
    expect(await ours()).toEqual([titles.overdue, titles.unset, titles.future, titles.otherWorkspace]);
    await expect(home.openCaseDueCell(titles.unset)).toHaveText('03/10');
  });
});
