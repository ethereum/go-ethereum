import { LATEST_GETH_RELEASE_URL } from '../constants';
import { fetchGitHub } from './fetchGitHub';

export const fetchLatestReleaseVersionAndName = () => {
  return fetchGitHub(LATEST_GETH_RELEASE_URL)
    .then(response => response.json())
    .then(release => {
      return {
        versionNumber: release.tag_name as string,
        releaseName: release.name as string
      };
    });
};
