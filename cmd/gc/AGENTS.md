# Controller usage accounting

Usage accounting runs as one background pass per city runtime. A tick joins an
in-flight pass without waiting or queuing another; the next launch copies its
candidate projection and captures the published config/provider pair, store
handles and clock. Background factory and attribution reads use those captured
inputs. Usage memos and retry floors belong to that single flight. Shutdown
fences launches, cancels and joins the pass before closing trace or storage,
including city stops that preserve sessions. Re-read interval identity before
writing usage markers so a slow sweep cannot commit a later wake or close.
