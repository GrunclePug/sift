"""Makes gallery-dl report a listing that broke off.

With output.jsonl, gallery-dl ends such a listing like a complete one: nothing on
stdout or stderr, and exit status 0. It keeps the error, though, and without
output.jsonl it would write it as a [-1, {...}] entry. This writes that entry.
"""

from gallery_dl import config, job


def run(self, _run=job.DataJob.run):
    status = _run(self)
    if getattr(self, "exception", None) is not None and self.file:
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
