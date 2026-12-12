#!/usr/bin/env python3
"""Run compiled Go benchmarks locally against synthetic fixtures.

No source checkout, production service, proxy, or production data is changed.
Raw results remain outside the repository. Each case includes an unchanged
baseline control and five alternating baseline/candidate pairs.
"""
import argparse
import hashlib
import json
import pathlib
import subprocess
import uuid
import shutil
import sys

MEASURE = r'''
import json,os,pathlib,subprocess,time,statistics,hashlib,resource
c=json.loads(CONFIG)
root=pathlib.Path(c['root']);data=pathlib.Path(c.get('storage_root') or root/'data');data.mkdir(parents=True,exist_ok=True)
env=dict(os.environ,GOMAXPROCS=str(c['procs']),TMPDIR=str(data))
def observation():
 out={'time':time.time(),'loadavg':pathlib.Path('/proc/loadavg').read_text().strip()}
 for name,path in [('frequency_khz',f'/sys/devices/system/cpu/cpu{str(c["cpu"]).split(",")[0].split("-")[0]}/cpufreq/scaling_cur_freq'),('governor',f'/sys/devices/system/cpu/cpu{str(c["cpu"]).split(",")[0].split("-")[0]}/cpufreq/scaling_governor')]:
  try:out[name]=pathlib.Path(path).read_text().strip()
  except OSError:pass
 out['cpu_frequencies_khz']={}
 out['thermal']={}
 out['throttle_counts']={}
 for cpu in pathlib.Path('/sys/devices/system/cpu').glob('cpu[0-9]*'):
  try:out['cpu_frequencies_khz'][cpu.name]=int((cpu/'cpufreq/scaling_cur_freq').read_text())
  except OSError:pass
  for name in ['core_throttle_count','package_throttle_count']:
   try:out['throttle_counts'][cpu.name+'/'+name]=int((cpu/'thermal_throttle'/name).read_text())
   except OSError:pass
 for hw in pathlib.Path('/sys/class/hwmon').glob('hwmon*'):
  try:
   if (hw/'name').read_text().strip()=='coretemp':out['thermal']={p.name:int(p.read_text())for p in hw.glob('temp*_input')}
  except OSError:pass
 return out
rows=[]
for repeat,variant in [(-2,'baseline')]+[(i,v) for i in range(5) for v in (['baseline','candidate'] if i%2==0 else ['candidate','baseline'])]+[(-1,'baseline')]:
 before=observation();started=time.monotonic();usage_before=resource.getrusage(resource.RUSAGE_CHILDREN)
 selected_benchmark=c.get(variant+'_benchmark') or c['benchmark']
 args=['nice','-n','10','taskset','-c',str(c['cpu']),str(root/variant),'-test.run','^$','-test.bench',selected_benchmark,'-test.benchtime',c['benchtime'],'-test.benchmem']
 label=f'{variant}-{repeat+1}';log_path=root/(label+'.log');log=log_path.open('w')
 process=subprocess.Popen(args,env=env,stdout=log,stderr=subprocess.STDOUT,text=True)
 peak_rss=peak_fds=write_bytes=0
 peak_current_rss=0;rss_at_peak={}
 host_samples=[];next_host_sample=started
 while process.poll() is None:
  if time.monotonic()>=next_host_sample:
   host_samples.append(observation());next_host_sample=time.monotonic()+5
  try:
   status=pathlib.Path(f'/proc/{process.pid}/status').read_text()
   memory={}
   for line in status.splitlines():
    if line.split(':',1)[0]in ['VmHWM','VmRSS','RssAnon','RssFile','RssShmem','VmSwap']:memory[line.split(':',1)[0]]=int(line.split()[1])
   peak_rss=max(peak_rss,memory.get('VmHWM',0))
   if memory.get('VmRSS',0)>peak_current_rss:peak_current_rss=memory['VmRSS'];rss_at_peak=memory
   peak_fds=max(peak_fds,len(list(pathlib.Path(f'/proc/{process.pid}/fd').iterdir())))
   for line in pathlib.Path(f'/proc/{process.pid}/io').read_text().splitlines():
    if line.startswith('write_bytes:'):write_bytes=max(write_bytes,int(line.split()[1]))
  except OSError:pass
  if time.monotonic()-started>c['timeout']:
   process.kill();process.wait();log.close();raise RuntimeError('benchmark timeout')
  time.sleep(.02)
 process.wait();log.close();output=log_path.read_text();usage_after=resource.getrusage(resource.RUSAGE_CHILDREN)
 if process.returncode:raise RuntimeError(label+': '+output)
 measurements=[];pending_case=None
 for line in output.splitlines():
  fields=line.split()
  if not fields:continue
  if fields[0].startswith('Benchmark'):
   pending_case=fields[0]
  elif pending_case and fields[0].isdigit():
   fields=[pending_case]+fields
  else:continue
  if len(fields)<4 or not fields[1].isdigit():continue
  try:metrics={fields[i+1]:float(fields[i]) for i in range(2,len(fields)-1,2)}
  except ValueError:raise RuntimeError('malformed benchmark result: '+line)
  if 'ns/op' not in metrics:continue
  name=fields[0];suffix='-'+str(c['procs'])
  if c['procs']>1 and name.endswith(suffix):name=name[:-len(suffix)]
  measurements.append({'case':name,'iterations':int(fields[1]),**metrics});pending_case=None
 if not measurements:raise RuntimeError('no benchmark cases executed')
 if c.get('case_name'):
  if len(measurements)!=1:raise RuntimeError('case-name requires exactly one benchmark result per run')
  measurements[0]['source_case']=measurements[0]['case'];measurements[0]['case']=c['case_name']
 row={'repeat':repeat,'variant':variant,'before':before,'after':observation(),'measurements':measurements,'host_samples':host_samples,'including_setup':{'cpu_seconds':usage_after.ru_utime+usage_after.ru_stime-usage_before.ru_utime-usage_before.ru_stime,'peak_rss_kib':peak_rss,'rss_at_peak_kib':rss_at_peak,'major_faults':usage_after.ru_majflt-usage_before.ru_majflt,'minor_faults':usage_after.ru_minflt-usage_before.ru_minflt,'pid':process.pid,'peak_fds':peak_fds,'write_bytes':write_bytes}}
 rows.append(row);(root/'raw.json').write_text(json.dumps(rows,indent=2));print(json.dumps({'repeat':repeat,'variant':variant,'cases':len(measurements)}),flush=True)
names={m['case'] for r in rows for m in r['measurements']};summary=[]
for name in sorted(names):
 variants={}
 for variant in ['baseline','candidate']:
  samples=[m for r in rows if r['variant']==variant and r['repeat']>=0 for m in r['measurements'] if m['case']==name];assert len(samples)==5,name
  variants[variant]={'median':{k:statistics.median(m[k] for m in samples) for k in samples[0] if k not in ['case','source_case','iterations']},'cv':statistics.stdev(m[c['metric']] for m in samples)/statistics.mean(m[c['metric']] for m in samples)}
 control=[m[c['metric']] for r in rows if r['repeat']<0 for m in r['measurements'] if m['case']==name];assert len(control)==2
 pairs=[(next(m[c['metric']] for r in rows if r['repeat']==i and r['variant']=='baseline' for m in r['measurements'] if m['case']==name),next(m[c['metric']] for r in rows if r['repeat']==i and r['variant']=='candidate' for m in r['measurements'] if m['case']==name))for i in range(5)]
 direction=sum((candidate>baseline if c['larger_is_better'] else candidate<baseline)for baseline,candidate in pairs)
 gains=[(candidate/baseline-1 if c['larger_is_better'] else baseline/candidate-1)for baseline,candidate in pairs]
 summary.append({'case':name,'variants':variants,'control_drift':abs(control[1]/control[0]-1),'candidate_faster_pairs':direction,'paired_gains':gains,'pairs_above_five_percent':sum(x>=.05 for x in gains)})
result={'configuration':c,'binary_sha256':{v:hashlib.sha256((root/v).read_bytes()).hexdigest() for v in ['baseline','candidate']},'samples':rows,'summary':summary}
(root/'results.json').write_text(json.dumps(result,indent=2));print(json.dumps({'finished':True,'root':str(root)}),flush=True)
'''


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--baseline', type=pathlib.Path, required=True)
    p.add_argument('--candidate', type=pathlib.Path, required=True)
    p.add_argument('--benchmark', required=True)
    p.add_argument('--baseline-benchmark', help='optional baseline-only benchmark expression')
    p.add_argument('--candidate-benchmark', help='optional candidate-only benchmark expression')
    p.add_argument('--case-name', help='common comparison name; requires one result per run')
    p.add_argument('--benchtime', default='50x')
    p.add_argument('--metric', default='ns/op', help='metric used for drift, variation and pair comparisons')
    p.add_argument('--larger-is-better', action='store_true')
    p.add_argument('--cpu', default='0', help='Linux CPU affinity list, e.g. 0-7')
    p.add_argument('--procs', type=int, default=1)
    p.add_argument('--timeout', type=int, default=600)
    p.add_argument('--output', type=pathlib.Path, required=True)
    p.add_argument('--storage-root', type=pathlib.Path, help='optional local synthetic data directory, e.g. /dev/shm')
    a = p.parse_args()
    a.output.mkdir(parents=True, exist_ok=True)
    token = uuid.uuid4().hex
    root=str(pathlib.Path.home()/'.cache/delver-efficiency'/token)
    pathlib.Path(root).mkdir(parents=True,mode=0o700)
    for variant in ['baseline','candidate']:
        shutil.copy2(getattr(a,variant).resolve(strict=True),pathlib.Path(root)/variant)
    config = {'storage_root':str(a.storage_root.resolve()/token) if a.storage_root else None,'root':root,'benchmark':a.benchmark,'baseline_benchmark':a.baseline_benchmark,'candidate_benchmark':a.candidate_benchmark,'case_name':a.case_name,'benchtime':a.benchtime,'cpu':a.cpu,'procs':a.procs,'timeout':a.timeout,'metric':a.metric,'larger_is_better':a.larger_is_better}
    (a.output/'configuration.json').write_text(json.dumps(config,indent=2))
    code = MEASURE.replace('CONFIG',repr(json.dumps(config)),1)
    result = subprocess.run([sys.executable,'-'],input=code,text=True)
    for name in ['raw.json','results.json']:
        if (pathlib.Path(root)/name).exists(): shutil.copy2(pathlib.Path(root)/name,a.output/name)
    if result.returncode:
        raise SystemExit(result.returncode)
    report=json.loads((a.output/'results.json').read_text())
    inconclusive=any(max(x['variants'][v]['cv'] for v in ['baseline','candidate'])>.1 or x['control_drift']>.1 for x in report['summary'])
    (a.output/'disposition.json').write_text(json.dumps({'inconclusive':inconclusive,'automatic_acceptance':False,'requires_resource_and_correctness_review':True},indent=2))
    print(json.dumps({'output':str(a.output),'inconclusive':inconclusive}))
    if inconclusive:
        raise SystemExit(2)


if __name__ == '__main__':
    main()
