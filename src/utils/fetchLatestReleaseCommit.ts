import { ALL_GETH_COMMITS_URL } from '../constants';

export const fetchLatestReleaseCommit = (versionNumber: string) => {
  // Deploy previews of fork PRs don't get the token; GitHub rejects 'Token undefined' but allows anonymous calls
  const token = process.env.GITHUB_TOKEN_READ_ONLY;
  const headers = new Headers(token ? { Authorization: 'Token ' + token } : {});

  return fetch(`${ALL_GETH_COMMITS_URL}/${versionNumber}`, { headers })
    .then(response => response.json())
    .then(commit => commit.sha.slice(0, 8));
};
