--
-- PostgreSQL database dump
--

\restrict ghmIx0oic3Q56hidp5mVeQdb1Y4E5tOHbmQhkP9jNiHfC5h7d7RAIsrcRiRfSoV

-- Dumped from database version 16.16 (Debian 16.16-1.pgdg13+1)
-- Dumped by pg_dump version 16.16 (Debian 16.16-1.pgdg13+1)

SET statement_timeout = 0;
SET lock_timeout = 0;
SET idle_in_transaction_session_timeout = 0;
SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;
SELECT pg_catalog.set_config('search_path', '', false);
SET check_function_bodies = false;
SET xmloption = content;
SET client_min_messages = warning;
SET row_security = off;

--
-- Name: dumped; Type: SCHEMA; Schema: -; Owner: manydb
--

CREATE SCHEMA dumped;


ALTER SCHEMA dumped OWNER TO manydb;

--
-- Name: f(); Type: FUNCTION; Schema: dumped; Owner: manydb
--

CREATE FUNCTION dumped.f() RETURNS text
    LANGUAGE plpgsql
    AS $$
BEGIN
  -- \restrict comment
  RETURN E'x\\y';
END $$;


ALTER FUNCTION dumped.f() OWNER TO manydb;

SET default_tablespace = '';

SET default_table_access_method = heap;

--
-- Name: child; Type: TABLE; Schema: dumped; Owner: manydb
--

CREATE TABLE dumped.child (
    id integer NOT NULL,
    note integer
);


ALTER TABLE dumped.child OWNER TO manydb;

--
-- Name: note; Type: TABLE; Schema: dumped; Owner: manydb
--

CREATE TABLE dumped.note (
    id integer NOT NULL,
    body text
);


ALTER TABLE dumped.note OWNER TO manydb;

--
-- Data for Name: child; Type: TABLE DATA; Schema: dumped; Owner: manydb
--

INSERT INTO dumped.child VALUES (1, 1);


--
-- Data for Name: note; Type: TABLE DATA; Schema: dumped; Owner: manydb
--

INSERT INTO dumped.note VALUES (1, 'plain');
INSERT INTO dumped.note VALUES (2, 'a line
\restrict inside
\connect too');
INSERT INTO dumped.note VALUES (3, 'back\slash; it''s');


--
-- Name: child child_pkey; Type: CONSTRAINT; Schema: dumped; Owner: manydb
--

ALTER TABLE ONLY dumped.child
    ADD CONSTRAINT child_pkey PRIMARY KEY (id);


--
-- Name: note note_pkey; Type: CONSTRAINT; Schema: dumped; Owner: manydb
--

ALTER TABLE ONLY dumped.note
    ADD CONSTRAINT note_pkey PRIMARY KEY (id);


--
-- Name: child child_note_fkey; Type: FK CONSTRAINT; Schema: dumped; Owner: manydb
--

ALTER TABLE ONLY dumped.child
    ADD CONSTRAINT child_note_fkey FOREIGN KEY (note) REFERENCES dumped.note(id);


--
-- PostgreSQL database dump complete
--

\unrestrict ghmIx0oic3Q56hidp5mVeQdb1Y4E5tOHbmQhkP9jNiHfC5h7d7RAIsrcRiRfSoV

