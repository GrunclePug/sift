"""Makes gallery-dl report a listing that broke off.

With output.jsonl, gallery-dl ends such a listing like a complete one: nothing on
stdout or stderr, and exit status 0. It keeps the error, though, and without
output.jsonl it would write it as a [-1, {...}] entry. This writes that entry, and
adds whether the listing failed because sift has no login for the site.
"""

from gallery_dl import config, exception, job


def needs_login(extractor, error):
    names = getattr(extractor, "cookies_names", None)
    if not names or extractor.cookies_check(names):
        return False
    if isinstance(error, (exception.AuthenticationError, exception.AuthorizationError)):
        return True
    if extractor.category != "instagram":
        return False
    # Instagram shows its login page instead, or a page without the user.
    return isinstance(error, exception.NotFoundError) or "login page" in str(error)


def run(self, _run=job.DataJob.run):
    status = _run(self)
    error = getattr(self, "exception", None)
    if error is not None and self.file:
        try:
            self.data[-1][-1]["needs_login"] = needs_login(self.extractor, error)
        except Exception:  # another gallery-dl may not have all of this
            pass
        self.out(self.data[-1])
    return status


job.DataJob.run = run


def keep_user_modules():
    """sift's module-sources option hides the user's own, so add those to it.

    gallery-dl is going through the option's list while it loads this module.
    """
    user = {}
    config.load(conf=user)
    if own := config.get(("extractor",), "module-sources", conf=user):
        config.get(("extractor",), "module-sources")[1:] = own


keep_user_modules()
