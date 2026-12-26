import json,os,sys
root,out=sys.argv[1:]; os.makedirs(out,exist_ok=True); P='pkg/syncer/pool/'
def mut(n,*edits):
    m={}
    for f,a,b in edits:
        s=m.get(f) or open(f'{root}/{P}{f}').read(); assert s.count(a)==1,(n,f,s.count(a),a); m[f]=s.replace(a,b)
    r={}
    for f,s in m.items():
        p=f'{out}/{n}-{f}'; open(p,'w').write(s); r[f'{root}/{P}{f}']=p
    json.dump({'Replace':r},open(f'{out}/{n}.json','w'))
mut('w01_from_the_start',('flight.go','	return all[fl.handed:]\n','	return all\n'))
mut('w02_index_unused',('flight.go','		all = fl.index\n','		all = nil\n'))
mut('w03_retries_with_nothing_left',('flight.go','		return len(r) > 0\n','		return true\n'))
mut('w04_unindexed_resumed',('flight.go','	return fl.handed == 0\n','	return true\n'))
mut('w05_index_not_copied',('flight.go','fl.index = slices.Clone(rs)','fl.index = rs'))
v='''			if !l.t.next(verifyRetry) {
				return l.ended(ctx, err)
			}
			l.cl.sh.retries[retryVerify].Add(1)
'''
mut('w06_reget_takes_a_token',('attempt.go',v,'''			if !l.t.next(verifyRetry) {
				return l.ended(ctx, err)
			}
			l.h.mu.Lock()
			took := l.cl.sh.budget.take(l.demand)
			l.h.mu.Unlock()
			if !took {
				return l.ended(ctx, err)
			}
			l.charged = true
			l.cl.sh.retries[retryVerify].Add(1)
'''))
mut('w07_reget_not_counted',('attempt.go',v,v.replace('			l.cl.sh.retries[retryVerify].Add(1)\n','')))
mut('w08_reget_waits',('attempt.go',v,v+'			if !l.pause(ctx, backoff(l.cl.f.store.id, l.name, errorRetry, l.t.errors)) {\n				return l.ended(ctx, err)\n			}\n'))
mut('w09_two_regets',('fixed.go','const maxVerifyRegets = 1','const maxVerifyRegets = 2'))
mut('w10_reget_outside_the_bound',('classify.go','		t.verify++\n		t.errors++\n		return t.errors < maxErrorAttempts\n','		t.verify++\n		return t.errors < maxErrorAttempts\n'))
mut('w11_corrupt_counts_toward_health',('classify.go','		return verdict{retry: verifyRetry}\n','		return verdict{retry: verifyRetry, counts: true, cause: remote.ErrCorrupt}\n'))
mut('w12_malformed_reget',('classify.go','	case errors.Is(err, remote.ErrMalformed):\n		return verdict{}\n','	case errors.Is(err, remote.ErrMalformed):\n		return verdict{retry: verifyRetry}\n'))
mut('w13_corrupt_without_its_hash',('fetch.go','r == noRetry || r == verifyRetry','r == noRetry'))
mut('w14_transient_with_a_hash',('fetch.go','if r := classify(err, remote.DirGet).retry; r == noRetry || r == verifyRetry {','{'))
mut('w15_stat_not_shown',('stats.go','				Verify:    rt[retryVerify].Load(),\n',''))
mut('w16_yielded_is_final',('attempt.go','		if l.more != nil && !l.more() {\n','		if tr.yielded || l.more != nil && !l.more() {\n'))
