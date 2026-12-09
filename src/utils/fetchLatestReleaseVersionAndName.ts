import { LATEST_GETH_RELEASE_URL } from '../constants';

export const fetchLatestReleaseVersionAndName = () => {
  // Deploy previews of fork PRs don't get the token; GitHub rejects 'Token undefined' but allows anonymous calls
  const token = process.env.GITHUB_TOKEN_READ_ONLY;
  const headers = new Headers(token ? { Authorization: 'Token ' + token } : {});

  return fetch(LATEST_GETH_RELEASE_URL, { headers })
    .then(response => response.json())
    .then(release => {
      return {
        versionNumber: release.tag_name as string,
        releaseName: release.name as string
      };
    });
};
