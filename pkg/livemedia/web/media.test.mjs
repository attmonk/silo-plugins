import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
const script=fs.readFileSync(new URL('./media.js',import.meta.url),'utf8');
function fixture(options={},Hls,reply){
 const requests=[],timers=[],cleared=[];let start,stop;
 const video={pause(){},load(){},removeAttribute(name){delete video[name]},canPlayType(){return true},play(){return Promise.resolve()}};
 const ctx=vm.createContext({window:{Hls},Hls,URL,location:{href:'https://silo.example/plugin'},setTimeout,clearTimeout,setInterval:(fn,ms)=>{timers.push({fn,ms});return timers.length},clearInterval(id){cleared.push(id)},fetch:async(path,options)=>{
  requests.push([path,options]);
  if(reply){const answer=reply(path,options);if(answer)return answer}
  if(path.endsWith('/start'))return new Promise(resolve=>{start=data=>resolve({ok:true,json:async()=>data})});
  if(path.endsWith('/stop'))return new Promise(resolve=>{stop=()=>resolve({ok:true,json:async()=>({})})});
  return {ok:true,json:async()=>({state:'ready'})};
 }});vm.runInContext(script,ctx);
 const media=new ctx.window.SiloLiveMedia({video,base:'/test',root:'',headers:()=>({}),loadLibraries:async()=>{},...options});
 return {media,video,requests,timers,cleared,get start(){return start},get stop(){return stop}};
}
const tick=()=>new Promise(resolve=>setImmediate(resolve));
test('stopped pending start releases its late server reservation',async()=>{
 const f=fixture();const playing=f.media.play('one');await tick();assert.ok(f.start);
 const stopping=f.media.stop();await stopping;
 f.start({sessionId:'old',path:'/test/relay/media',container:'hls'});await playing;
 assert.ok(f.requests.some(([p,o])=>p.endsWith('/stop')&&JSON.parse(o.body).sessionId==='old'));
 f.stop();
});
test('a stop while an earlier stop is pending cannot revive playback',async()=>{
 const f=fixture();f.media.session='old';
 const playing=f.media.play('one');await tick();
 await f.media.stop();f.stop();await playing;
 assert.equal(f.requests.filter(([p])=>p.endsWith('/start')).length,0);
});

test('source HLS tuning applies to direct playback while converted and rewind playlists keep their own window',async()=>{
 for(const mode of ['direct','compatible','rewind']) {
  let config;
  class Hls {
   static isSupported(){return true};static Events={ERROR:'error'};
   constructor(options){config=options};on(){};loadSource(){};attachMedia(){};destroy(){}
  }
  const f=fixture({hlsOptions:{liveSyncDuration:24,liveMaxLatencyDuration:48,maxBufferLength:48}},Hls);
  const playing=f.media.play('one',mode);await tick();f.start({sessionId:'play',path:'/test/media',container:'hls'});await playing;
  assert.equal(config.liveSyncDuration,mode==='direct'?24:6);
  assert.equal(config.liveMaxLatencyDuration,mode==='direct'?48:mode==='rewind'?Infinity:18);
  const stopped=f.media.stop();f.stop();await stopped;
 }
});

test('file playback streams the relay path natively, keeps its heartbeat while paused and stops on teardown',async()=>{
 let libraries=0,errors=[];
 class Hls{static isSupported(){throw new Error('hls.js must not load for files')}}
 const f=fixture({loadLibraries:async()=>{libraries++},onError:message=>errors.push(message),root:'https://silo.example/plugins/8'},Hls);
 f.video.pause=()=>{f.video.paused=true};
 const playing=f.media.playFile('movie-1');await tick();
 const [path,init]=f.requests.find(([p])=>p.endsWith('/start'));
 assert.equal(path,'/test/api/media/start');
 assert.deepEqual(JSON.parse(init.body),{channelId:'movie-1',mode:'file',rewind:false,reservationId:''});
 f.start({sessionId:'file-session',path:'/test/relay/media?session_id=file-session&resource=input',mode:'file',container:'mp4'});await playing;
 assert.equal(f.video.src,'https://silo.example/plugins/8/test/relay/media?session_id=file-session&resource=input');
 assert.equal(libraries,0);assert.ok(!f.media.ts&&!f.media.hls,'no hls.js or mpegts player for files');
 assert.equal(f.timers.length,1);assert.equal(f.timers[0].ms,20000);
 // Pausing does not stop the lease heartbeat: it fires and polls status.
 f.video.paused=true;f.timers[0].fn();await tick();
 assert.ok(f.requests.some(([p])=>p==='/test/api/media/status?session_id=file-session'));
 assert.ok(!f.cleared.includes(1),'the heartbeat timer must outlive a pause');
 const stopping=f.media.stop();await tick();
 const stopRequest=f.requests.find(([p])=>p.endsWith('/stop'));
 assert.equal(JSON.parse(stopRequest[1].body).sessionId,'file-session');
 assert.ok(f.cleared.includes(1),'teardown clears the heartbeat');assert.equal(f.video.src,undefined);
 f.stop();await stopping;assert.deepEqual(errors,[]);
});

test('file playback survives a transient heartbeat failure but ends when the server drops the session',async()=>{
 let outcome='network';const errors=[];
 const f=fixture({onError:message=>errors.push(message)},undefined,(path)=>{
  if(!path.includes('/status'))return null;
  if(outcome==='network')return Promise.reject(new Error('offline'));
  return {ok:false,status:404,json:async()=>({error:'Playback session not found.'})};
 });
 const playing=f.media.playFile('movie-1');await tick();
 f.start({sessionId:'s',path:'/test/relay/media?session_id=s&resource=input',mode:'file'});await playing;
 f.timers[0].fn();await tick();await tick();
 assert.deepEqual(errors,[],'a dropped request must not end a movie');
 outcome='gone';f.timers[0].fn();await tick();await tick();
 assert.deepEqual(errors,['Playback session not found.']);
 f.stop?.();
});

test('a decode error on a file reports a plain message instead of retrying with live conversion',async()=>{
 const errors=[];const f=fixture({onError:message=>errors.push(message)});
 const playing=f.media.playFile('movie-1');await tick();
 f.start({sessionId:'s',path:'/test/relay/media?session_id=s&resource=input',mode:'file'});await playing;
 f.video.error={code:4};f.video.onerror();await tick();
 assert.equal(errors.length,1);
 assert.equal(f.requests.filter(([p,o])=>p.endsWith('/start')).length,1,'file playback must not fall back to compatible mode');
 f.stop?.();
});
