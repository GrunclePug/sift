-- What the released sift 0.11.2 added to the library in sift.sql from two pages with
-- videos of their own: yt-dlp found s1, s2 and s3 on the first one, and gallery-dl
-- c1, c2 and c3 on the second one, of which this version saved only c1. Then s2 was
-- approved, and s3 and c1 were rejected.
INSERT INTO sources VALUES(2,1,'generic','https://a.test/shows','https://a.test/shows',1,0,1,0,0,'','','auto',1,'2026-12-24T22:44:45Z','','2026-12-24T22:44:45Z','2026-12-24T22:44:45Z');
INSERT INTO sources VALUES(3,1,'generic','https://a.test/clips','https://a.test/clips',1,0,1,0,0,'','','gallery-dl',1,'2026-12-24T22:44:46Z','','2026-12-24T22:44:45Z','2026-12-24T22:44:46Z');
INSERT INTO items VALUES(9,1,2,'generic','s1','https://a.test/shows','https://a.test/shows','Queued','','video','pending','','2026-12-24T22:44:45Z','','','','','https://a.test/shows',0,0,0.0,0,'','','','',NULL,NULL,0,'');
INSERT INTO items VALUES(10,1,2,'generic','s2','https://a.test/shows','https://a.test/shows#2','Approved','','video','approved','','2026-12-24T22:44:45Z','2026-12-24T22:44:47Z','','library/demo/generic/video/undated_s2_Approved.mp4','','https://a.test/shows',0,0,0.0,31,'video/mp4','','e690039e7c2976e7c1917b284b5947f1ad8bbc763d7b18fc60ed48f31a1720ec','',NULL,NULL,0,'');
INSERT INTO items VALUES(11,1,2,'generic','s3','https://a.test/shows','https://a.test/shows#3','Rejected','','video','rejected','','2026-12-24T22:44:45Z','2026-12-24T22:44:47Z','','','','https://a.test/shows',0,0,0.0,0,'','','','',NULL,NULL,0,'');
INSERT INTO items VALUES(12,1,3,'generic','c1','https://a.test/clips','https://a.test/clips','Rejected clip','','video','rejected','','2026-12-24T22:44:46Z','2026-12-24T22:44:47Z','','','','ytdl:https://cdn.a.test/c1.mp4',0,0,0.0,0,'','','','',NULL,NULL,0,'');
INSERT INTO rejected_sources VALUES(1,'generic','s3','https://a.test/shows','https://a.test/shows#3','Rejected','Demo','2026-12-24T22:44:47Z','video',0.0,'','','https://a.test/shows',1,2);
INSERT INTO rejected_sources VALUES(2,'generic','c1','https://a.test/clips','https://a.test/clips','Rejected clip','Demo','2026-12-24T22:44:47Z','video',0.0,'','','ytdl:https://cdn.a.test/c1.mp4',1,3);
