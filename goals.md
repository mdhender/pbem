I would design it as a turn-oriented file exchange rather than a general-purpose file sharing website. Think of it as a post office for PBeM games: players submit orders, gamemasters collect orders and distribute reports, and the website maintains the history of those exchanges.

It should know about games, players, and turns, but it should know almost nothing about the rules or mechanics of any particular game. It should work equally well for a computer-moderated game like Olympia and a completely human-moderated game.

The primary design goal should be that a returning player can log in, download a turn report, and upload new orders without having to navigate a complicated application.
1. Users and roles
I would distinguish between site-wide roles and game-specific roles. An account is an identity; a role is a set of permissions granted within a particular scope.

Someone might be a gamemaster in one game and a player in three others, without requiring multiple accounts.
Capability	Administrator	Gamemaster	Player
Manage site accounts	✓		
Create and archive games	✓		
Assign gamemasters	✓		
Assign administrators	✓		
Initiate password resets	✓		
Manage game membership		✓	
Invite players to a game		✓	
Manage game content		✓	
Create and manage turns		✓	
View all game submissions		✓	
Upload player reports		✓	
Publish turn results		✓	
Upload own orders			✓
Delete own eligible files			✓
Download own reports			✓
View own turn history			✓

I would not automatically grant administrators gamemaster privileges. An administrator who wants to participate in a game should be assigned the appropriate game-specific role.

Administrators manage the service. Gamemasters manage games. Players play games.
2. Player experience
The player interface should be exceptionally simple. Most players should never need to visit more than two pages during a normal turn.
My Games
This is the default landing page after signing in.
My Games




Olympia — G4
Player · The Free Lords of WestmarchTurn 17 · Due December 4

 Orders submitted




T'Nyc — Alpha
Player · Colony 104Turn 6 · Due December 5

 Awaiting orders

New turn report available




Westmarch — Campaign I
GamemasterTurn 12 · Due December 6

14 of 22 players have submitted orders



Each game displays its current state without requiring the user to open it. Games requiring attention could appear first.
Player game page
The current turn is the focus of this page. Historical turns and reference materials are secondary.
My Games / Olympia — G4Olympia — G4
The Free Lords of Westmarch · Faction 104Current turn

Accepting orders

Turn 17
Orders due Friday, December 4, 2026, at 18:00 UTC.

Your orders
Drop your order files here
or browse for filesChoose files


orders-17.txt
4.2 KB · Uploaded November 28, 10:42 AM

 Your orders have been received.

Latest reports
report-16.txt
28.4 KB

map-16.png
142 KB

newsletter-16.pdf
210 KB


Turn history

16 previous turns

Game resources



There should be no separate submission form, mandatory comments, or confirmation button. A successful upload constitutes a submission.

Players should be able to replace their orders as often as necessary before the turn is locked. The website should clearly indicate which files the gamemaster will receive.
3. Gamemaster experience
The gamemaster interface is essentially a turn-processing control panel.
Turn dashboard
My Games / Olympia — G4 / ManageTurn 17
Accepting orders

Due December 4 · 18:00 UTC
Expected24

Submitted18

Missing6




 Download all orders

 Lock turn



Player	Status	Files
104 — Westmarch	Submitted	2
105 — Black Company	Submitted	1
106 — Silver League	Missing	0
107 — Greyhaven	Submitted	1
108 — Free Traders	Missing	0
109 — Iron Kingdom	Submitted	3

Showing 6 of 24 players
Turn processing
Export orders
Download submissions as a ZIP archive.

Import reports
Upload and assign reports to players.

Publish results
Release reports to their recipients.


The gamemaster should spend very little time managing individual files. Bulk operations are especially important for computer-moderated games.
Exporting orders
The gamemaster downloads a ZIP archive with a predictable directory structure.
olympia-g4-turn-017/
    manifest.json
    orders/
        104/
            orders.txt
        105/
            orders.txt
        106/
        107/
            orders.txt
            notes.txt


The manifest could identify player IDs, game-specific identifiers, filenames, submission timestamps, and file checksums.

This would allow game engines and supporting utilities to automate the import of orders without requiring the website to understand their contents.
Importing reports
The corresponding report archive might look like this:
olympia-g4-turn-017/
    reports/
        104/
            report.txt
            map.png
        105/
            report.txt
        106/
            report.txt
    shared/
        newsletter.pdf
        world-map.png


The website validates the archive, identifies recipients, and presents a preview before publication.
Report import preview
Matched players24/24

Private files48

Shared files2



 All recipients recognized

 No conflicting filenames

Reports are staged. Players cannot see them yet.
Cancel
Confirm import



Publication should be atomic. Either everyone's reports become available or nobody's do. This prevents some players from gaining an advantage by receiving their reports early.
4. Turn lifecycle
Turns should be first-class entities, not merely folders.

State	Player permissions	Gamemaster permissions
Draft	None	Configure turn
Open	Upload, replace, delete orders	Monitor submissions
Locked	View and download orders	Export and process orders
Published	Download reports	Manage results
Archived	Read-only history	View historical content

I would allow the gamemaster to reopen a locked turn. PBeM games frequently have exceptional circumstances, and the software should not get in the way of reasonable accommodations.

I would also separate the submission deadline from the turn lock. A deadline can pass without automatically preventing submissions. Whether to accept late orders should be a game-level setting.

Turn publication could optionally open the next turn in the same operation.
5. Account management and authentication
Your invitation-only approach is particularly appropriate for this type of service.

There should be no public registration, OAuth, social login, or dependence on an external identity provider.
Invitations
An administrator can issue a site invitation, while a gamemaster can issue an invitation associated with a particular game.
Invite a player
Email addressplayer@example.com

GameOlympia — G4




Player identifier104
Display nameThe Free Lords of Westmarch
Invitation expires7 days




Create invitation


An invitation creates a single-use token. If the recipient already has an account, accepting the invitation adds the game membership rather than creating a duplicate account.

An invitation should be deliverable either by email or by copying the invitation URL and sending it through Discord or another channel.
Authentication policies
Feature	Recommended behavior
Login	Email address and password
Display name	Independent of email address
Password storage	bcrypt
Sessions	Secure, HttpOnly cookies
Account creation	Invitation only
Password changes	User initiated
Forgotten password	Single-use reset link
Administrative reset	Initiates reset, never sets password
Account suspension	Revokes active sessions
Invitation expiration	7 days
Password reset expiration	1 hour

Administrators should never see passwords, temporary passwords, or password-reset tokens.

An administrator initiating a password reset should not automatically invalidate the existing password merely by requesting the reset. Otherwise, accidental or repeated reset requests could lock users out.
Email
I would limit the system to two essential transactional email types:
Email	Purpose
Invitation	Join the site or a game
Password reset	Recover access to an account

No submission receipts, deadline reminders, newsletters, turn announcements, or report attachments by default.

The website itself is the authoritative source of information, not the player's inbox.
6. File management
I would recognize five categories of content.
Category	Uploaded by	Visible to
Orders	Player	Player and gamemasters
Private reports	Gamemaster	Recipient and gamemasters
Shared reports	Gamemaster	Game members
Game resources	Gamemaster	Game members
GM working files	Gamemaster	Gamemasters

Game resources would include things such as rules, maps, order templates, house rules, and introductory materials that are not associated with a particular turn.

I would avoid a general-purpose directory hierarchy in the browser. The game and turn already provide the organization that matters.
Deletion and versioning
This is one area where I would distinguish between what users see and what the system retains.
File	Deletion policy
Unprocessed orders	Player may delete or replace
Locked orders	Immutable to player
Historical orders	May be hidden by player
Private reports	May be hidden by recipient
Shared resources	Gamemaster controls deletion
Staged reports	Gamemaster may delete or replace
Published reports	Corrections should be versioned

Players should be able to clean up their own file listings without destroying the gamemaster's historical record.

Consider a player who claims that the gamemaster processed the wrong set of orders. The system should be able to establish exactly which files were present when the turn was locked.

I would implement soft deletion and retain replaced submissions for a configurable period. The authoritative set of orders at turn lock should remain part of the game's history.
7. Historical turns
A player's history should be easy to browse and export.
Turn history
Olympia — G4 · Faction 104Turn	Published	Orders	Reports
Turn 16	Nov 27	1 file	3 files
Turn 15	Nov 20	1 file	3 files
Turn 14	Nov 13	1 file	3 files
Turn 13	Nov 6	1 file	3 files
Turn 12	Oct 30	1 file	3 files


Download complete game history



Both players and gamemasters should be able to export their entire accessible game history as a ZIP archive.

A player who retires from a game should normally retain read-only access to their historical reports and orders, without receiving new game content.

This is important for games that might run for years.
8. Administration
The administration interface should be deliberately boring.
Site administration
Accounts86

Active games7

Storage used1.8 GB



Accounts
Invite, suspend and manage users

Games
Create, configure and archive games

Role management
Assign administrators and gamemasters

Invitations
Review, revoke and reissue invitations

Storage
Quotas, usage and retention

Audit log
Review administrative actions

Site settings
Email, security and defaults


I would favor suspension and archival over permanent deletion. Administrators should be able to manage accounts without inadvertently destroying years of game history.
9. Data model
The underlying data model can remain relatively small.

Entity	Responsibility
Account	Authentication and personal identity
SiteRole	Site-wide administrative permissions
Game	Game configuration and identity
Membership	Relationship between account and game
Position	What a player controls in a game, and its game-specific identifier
PositionAssignment	Which member controls a position, and when
Turn	Turn number, deadline and lifecycle
File	Content metadata, visibility and ownership
Invitation	Account creation or membership authorization
Session	Authenticated browser sessions
PasswordReset	Expiring recovery tokens
AuditEvent	Significant system actions

One important distinction is that a player's game identifier is not their account identifier.

For example, a user may have account 42, play faction 104 in Olympia, and control colony 27 in T'Nyc. The file export and import system should use game-specific identifiers.

Position is a separate entity. A game's factions, colonies, or characters are positions; a player may control several, and a position can transfer between accounts. Orders and private reports belong to the position, so they follow it when it changes hands.
10. Technical architecture
Given your preference for Go, SQLite, HTMX, and small DigitalOcean droplets, I think this is an exceptionally good fit for a traditional server-rendered web application. There is very little here that justifies a SPA. 

Component	Implementation
Application	Single Go executable
HTTP routing	net/http or chi
Rendering	html/template
Interactivity	HTMX
Styling	Simple CSS or Tailwind
Database	SQLite
File storage	Local filesystem
Authentication	bcrypt and session cookies
Reverse proxy	Caddy
Email delivery	SMTP relay
Deployment	Linux, systemd
Backups	Daily off-server backups

I would store file contents on the filesystem and their metadata in SQLite.

Files should be stored using generated identifiers, not user-supplied filenames. All downloads should pass through an authorization check in the Go application. The upload directory should never be directly served by Caddy.

SHA-256 fingerprints would be useful for integrity checking, duplicate detection, and proving which orders were processed.
Security considerations
The application should account for malicious or simply malformed uploads from the beginning. That includes file-size limits, storage quotas, ZIP extraction limits, path traversal prevention, CSRF protection, authorization on every download, rate-limited login attempts, and transactional file imports.

Game reports containing HTML should either be downloaded as attachments or rendered in an isolated environment. They should not be allowed to execute arbitrary JavaScript in the site's authenticated origin.

Backups must include both the database and file contents in a consistent state.
11. What I would deliberately leave out
The temptation will be to turn this into a comprehensive PBeM gaming platform. I would resist that.
Feature	Reason to exclude
Discussion forums	Discord already serves this purpose
Private messaging	Adds moderation and complexity
Game discovery	Invitation-only service
Order language validation	Game-engine responsibility
Game engine execution	Couples the service to specific engines
Online document editing	Unnecessary for file exchange
Public player profiles	Little practical benefit
Email-based order submission	Creates a second intake workflow
Public file-sharing links	Complicates access control
Payments	Unrelated to the core service
Generic file synchronization	Not needed for turn-based games
Orders for future turns ("vacation mode")	Keeps uploading and locking simple: orders go to the one open turn

Eventually, an authenticated API and a small command-line client would be worthwhile. A computer-moderated game could then download its orders and upload its reports without requiring the gamemaster to interact with the website manually.

The website should never have to execute the game engine itself.
12. Minimum viable product
I would develop the application in eight fairly independent milestones.
Milestone	Deliverable
1. Authentication	Invitations, login, logout, password resets
2. Administration	Accounts, games, role assignments
3. Membership	Game invitations, player identifiers, player management
4. Turns	Create, open, lock and publish turns
5. Player files	Upload, download, replace and delete orders
6. GM files	Bulk order export, report import and publication
7. History	Historical turns, shared resources, archive downloads
8. Operations	Audit logging, quotas, backups and deployment

The first six milestones would produce a usable service for running an actual PBeM game.
13. Open design decisions
There are a handful of decisions I would settle before writing much code.
Question	My proposed default
Can a player control multiple positions in one game?	Design for it, even if initially restricted
Can a game have multiple gamemasters?	Yes
Can gamemasters invite people without administrator approval?	Yes, within their games
Can administrators read private game files?	Not through ordinary administrative permissions
Can players submit multiple order files?	Yes
Can players submit after the deadline?	Configurable per game
Can gamemasters reopen turns?	Yes, with an audit record
Can reports be corrected after publication?	Yes, with version history
Can multiple turns be open simultaneously?	No, initially
Does publication automatically open the next turn?	Optional
Are turn numbers necessarily integers?	Use an internal sequence and configurable display label
Can retired players access historical files?	Yes
Are deleted files permanently removed?	According to a configurable retention policy

These are proposed defaults rather than requirements you have already established. In particular, multiple positions per player, historical file retention, and the authority granted to gamemasters when inviting new users deserve further discussion.

The guiding principle
I would measure the success of the application by how little time people spend using it.

For a player:

Log in → Download report → Upload orders → Leave.

For a gamemaster:

Lock turn → Download orders → Process externally → Upload reports → Publish.

For an administrator:

Create game → Assign gamemaster → Get out of the way.

If those three workflows remain simple, everything else is supporting infrastructure.

