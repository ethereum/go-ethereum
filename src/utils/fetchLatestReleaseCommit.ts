import { ALL_GETH_COMMITS_URL } from '../constants';
import { fetchGitHub } from './fetchGitHub';

export const fetchLatestReleaseCommit = (versionNumber: string) => {
  return fetchGitHub(`${ALL_GETH_COMMITS_URL}/${versionNumber}`)
    .then(response => response.json())
    .then(commit => commit.sha.slice(0, 8));
};
