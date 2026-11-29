#!/usr/bin/env python3
"""Exact disk-backed grouping of a hash-only frontier audit. No network requests."""
import os
os.umask(0o077)
import argparse,gzip,json,sqlite3,pathlib,sys
p=argparse.ArgumentParser();p.add_argument('input');p.add_argument('--database',required=True);p.add_argument('--output',required=True);a=p.parse_args()
path=pathlib.Path(a.database)
if path.exists():raise SystemExit('Database must be a new isolated file')
c=sqlite3.connect(path);c.execute('pragma temp_store=FILE');c.execute('pragma cache_size=-65536');c.execute('create table staging(uri blob,payload blob,origin blob,receipt blob,depth integer,hops integer,attempt integer,normal integer,candidate text,better integer,replay blob)');rows=[];header=None;summary=None;count=0
source=sys.stdin.buffer if a.input=='-' else open(a.input,'rb');source=gzip.GzipFile(fileobj=source) if a.input.endswith('.gz') else source
for line in source:
 r=json.loads(line)
 if summary is not None:raise SystemExit('Data after audit summary')
 if r['kind']=='header':
  if header is not None or r.get('format')!=1:raise SystemExit('Unsupported or duplicate audit header')
  header=r
 elif r['kind']=='staged':
  if header is None:raise SystemExit('Missing audit header')
  rows.append(tuple(bytes.fromhex(r[k]) for k in ('uri_hash','payload_hash','origin_hash','receipt_hash'))+(r['depth'],r['hops'],r['attempt'],int(r['normal']),r['candidate_state'],int(r['better_path']),bytes.fromhex(r.get('replay_hash',''))));count+=1
  if len(rows)==10000:c.executemany('insert into staging values(?,?,?,?,?,?,?,?,?,?,?)',rows);c.commit();rows=[]
 elif r['kind']=='summary':summary=r
 else:raise SystemExit('Unknown audit record')
c.executemany('insert into staging values(?,?,?,?,?,?,?,?,?,?,?)',rows);c.commit()
if not summary or not summary.get('complete') or summary['staged_records']!=count or summary['read_timestamp']!=header['read_timestamp']:raise SystemExit('Incomplete audit; results are not valid')
c.execute('create index staging_uri on staging(uri)');c.execute('create index staging_payload on staging(payload)');c.commit()
def scalar(q):return c.execute(q).fetchone()[0]
unique=scalar('select count(*) from (select uri from staging group by uri)');payloads=scalar('select count(*) from (select payload from staging group by payload)')
out={'complete':True,'snapshot_timestamp':header['read_timestamp'],'logical_sha256':summary['logical_sha256'],'namespaces':summary['namespaces'],'staged_records':count,'unique_canonical_urls':unique,'duplicate_url_records':count-unique,'exact_duplicate_payload_records':count-payloads,'cross_origin_url_groups':scalar('select count(*) from (select uri from staging group by uri having count(distinct origin)>1)'),'different_traversal_url_groups':scalar('select count(*) from (select uri from staging group by uri having min(depth)!=max(depth) or min(hops)!=max(hops))'),'already_admitted_records':scalar("select count(*) from staging where candidate!=''"),'better_path_records':scalar('select count(*) from staging where better=1'),'different_retry_url_groups':scalar('select count(*) from (select uri from staging group by uri having min(attempt)!=max(attempt))'),'mixed_priority_url_groups':scalar('select count(*) from (select uri from staging group by uri having min(normal)!=max(normal))'),'different_replay_url_groups':scalar('select count(*) from (select uri from staging group by uri having count(distinct replay)>1)'),'unknown_replay_records':scalar('select count(*) from staging where length(replay)=0'),'distinct_receipts':scalar('select count(*) from (select receipt from staging group by receipt)'),'note':'Duplicate URL counts alone do not establish safely discardable work; receipts, provenance, and traversal obligations remain distinct.'}
pathlib.Path(a.output).write_text(json.dumps(out,indent=2)+'\n');print(json.dumps(out));c.close()
