import { LAST_COMMIT_BASE_URL } from '../constants';

export const getLastModifiedDate = async (filePath: string) => {
  // Without the token (deploy previews of fork PRs), skip the date: one anonymous call per page
  // would use up GitHub's rate limit before the downloads page needs it
  const token = process.env.GITHUB_TOKEN_READ_ONLY;
  if (!token) return undefined;
  const headers = new Headers({
    // About personal access tokens https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/creating-a-personal-access-token#about-personal-access-tokens
    Authorization: 'Token ' + token
  });
  const urlWithIndex = new URL(LAST_COMMIT_BASE_URL);
  urlWithIndex.searchParams.set('path', `${filePath}/index.md`);
  urlWithIndex.searchParams.set('page', '1');
  urlWithIndex.searchParams.set('per_page', '1');
  urlWithIndex.searchParams.set('sha', 'website');
  const urlWithoutIndex = new URL(urlWithIndex);
  urlWithoutIndex.searchParams.set('path', `${filePath}.md`);

  return fetch(urlWithIndex, { headers })
    .then(res => res.json())
    .then(commits => commits[0].commit.committer.date)
    .catch(_ =>
      fetch(urlWithoutIndex, { headers })
        .then(res => res.json())
        .then(commits => commits[0].commit.committer.date)
        .catch(console.error)
    );
};
