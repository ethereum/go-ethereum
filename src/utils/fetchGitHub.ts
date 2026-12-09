// The GitHub endpoints used here are public: the token only raises the rate limit.
// Fork deploy previews don't get it, and an expired token gets 401, so fall back to an anonymous call.
export const fetchGitHub = async (url: string) => {
  const token = process.env.GITHUB_TOKEN_READ_ONLY;
  if (token) {
    const res = await fetch(url, { headers: { Authorization: 'Token ' + token } });
    if (res.status !== 401) return res;
    console.warn(`GitHub rejected GITHUB_TOKEN_READ_ONLY (401) for ${url}, retrying without it`);
  }
  return fetch(url);
};
